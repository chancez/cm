package server

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"

	"github.com/chancez/cm/internal/sshagent"
)

// socketLink is a socket path a session is given that never changes, and where it was last pointed. The
// session's agent is one, under SSH_AUTH_SOCK. See internal/sshagent.
type socketLink struct {
	path   string
	target string
	// synced is that target is where path is known to lead. False until the first sync for a link whose
	// target is unknown, which is an adopted session's.
	synced bool
}

// setAgentLink gives the session its agent socket. Empty leaves it without one, which is what a test
// session and a runtime directory too deep for a socket path both get.
//
// knownTarget is where the link already leads when the caller just pointed it, so the first sync does not
// rewrite it; empty means unknown, and the first sync writes whatever it decides.
func (s *Session) setAgentLink(link, knownTarget string) {
	s.setLink(sshagent.EnvVar, link, knownTarget)
}

// setLink gives the session a socket link under the variable env, as setAgentLink does for its agent.
func (s *Session) setLink(env, link, knownTarget string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if link == "" {
		delete(s.links, env)
		return
	}
	if s.links == nil {
		s.links = make(map[string]*socketLink, 1)
	}
	s.links[env] = &socketLink{path: link, target: knownTarget, synced: knownTarget != ""}
}

// linkPath is where the session's link under env is, empty when it has none.
func (s *Session) linkPath(env string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.links[env]; l != nil {
		return l.path
	}
	return ""
}

// setForwardLinks gives the session where its link for a forwarded variable goes, for a variable a client
// offers that the session has no link for yet. Nil, or a func returning empty, makes none.
func (s *Session) setForwardLinks(path func(variable string) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forwardLink = path
}

// noteClientSockets records the agent and the forwards a client offers and repoints the session's links
// where that changes who they should follow. Read-only clients are recorded and never followed: a follower
// drives nothing, so its sockets are not the ones the person at the keyboard means.
//
// A forward the session has no link for gets one, so a session created without it can still reach it
// through `cm get-env`, which records the link for this client. Its shell was not born with the variable,
// and a variable cannot be added to a running process from outside.
func (s *Session) noteClientSockets(tok *attachToken, agent string, forwards map[string]string) {
	if tok == nil {
		return
	}
	s.mu.Lock()
	if cs := s.clientSizes[tok]; cs != nil {
		cs.sockets = maps.Clone(forwards)
		if agent != "" {
			if cs.sockets == nil {
				cs.sockets = make(map[string]string, 1)
			}
			cs.sockets[sshagent.EnvVar] = agent
		}
	}
	for variable := range forwards {
		if _, ok := s.links[variable]; ok || s.forwardLink == nil {
			continue
		}
		if path := s.forwardLink(variable); path != "" {
			if s.links == nil {
				s.links = make(map[string]*socketLink, 1)
			}
			s.links[variable] = &socketLink{path: path}
		}
	}
	s.mu.Unlock()
	s.syncLinks()
}

// takeClientForwardsLocked returns the forwards a client offered, for removing once it has gone. Callers must
// hold mu, and call it before the client's entry is deleted.
func (s *Session) takeClientForwardsLocked(tok *attachToken) []string {
	cs := s.clientSizes[tok]
	if cs == nil {
		return nil
	}
	var out []string
	for variable, path := range cs.sockets {
		if variable != sshagent.EnvVar {
			out = append(out, path)
		}
	}
	return out
}

// removeForwards deletes the sockets a client that has left forwarded, once no link leads to them.
//
// sshd leaves the file of a stream-local forward behind when its connection ends, and a host configured
// with `StreamLocalBindUnlink no`, the default, then refuses to bind that path again. The client picks a
// fresh path per connection for that reason, so without this every attach would leave one more dead socket
// in /tmp. The agent is not here: sshd makes and removes that one itself.
//
// Checked again before removing, so a path that has since become something other than a socket of this
// user's is left alone.
func removeForwards(log *slog.Logger, paths []string) {
	for _, path := range paths {
		if err := ownSocket(path); err != nil {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("removing a forwarded socket failed", "path", path, "error", err)
		}
	}
}

// forwardVariable is what a forward may be named: a portable environment variable name.
var forwardVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// usableForwards keeps the forwards a client offers that this server will follow, logging the rest.
//
// The checks are on the socket rather than on the client, which is this user over ssh and could run
// anything here anyway. What they catch is a path that is not what the client meant it to be: a forward sshd
// failed to bind, or a socket somebody else made at the path first in a shared /tmp, which a link would
// otherwise hand every secret request to.
//
// SSH_AUTH_SOCK is refused because the agent has its own field and its own rules: it is ssh's forward, made
// and removed by sshd.
func usableForwards(log *slog.Logger, forwards map[string]string) map[string]string {
	var out map[string]string
	for _, variable := range slices.Sorted(maps.Keys(forwards)) {
		path := forwards[variable]
		var err error
		switch {
		case !forwardVariable.MatchString(variable):
			err = errors.New("not a variable name")
		case variable == sshagent.EnvVar:
			err = errors.New("the agent is offered as ssh_agent")
		case !filepath.IsAbs(path):
			err = errors.New("not an absolute path")
		default:
			err = ownSocket(path)
		}
		if err != nil {
			log.Info("not following a forwarded socket", "variable", variable, "path", path, "error", err)
			continue
		}
		if out == nil {
			out = make(map[string]string, len(forwards))
		}
		out[variable] = path
	}
	return out
}

// ownSocket reports why path is not a socket owned by this process's user, nil when it is.
func ownSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("not a socket: %s", info.Mode().Type())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return errors.New("owned by another user")
	}
	return nil
}

// driverLocked is the client whose sockets the session's links lead to: the one that typed most recently,
// or when nobody has typed, the one that attached most recently. Nil when only followers are attached.
//
// The driver's sockets or nothing, rather than falling through to another client's when the driver has
// none. Falling through would send a `git push` typed on one laptop to the other laptop's agent for
// approval, where nobody is looking. A driver without forwarding gets an error it can see instead.
//
// Reservations count, so the creating client's agent is chosen before its attach completes, which is
// around when the session's shell first prompts. Callers must hold mu.
func (s *Session) driverLocked() *clientSize {
	var best *clientSize
	for _, cs := range s.clientSizes {
		if cs.readOnly {
			continue
		}
		if best == nil || cs.lastInputAt.After(best.lastInputAt) ||
			(cs.lastInputAt.Equal(best.lastInputAt) && cs.order > best.order) {
			best = cs
		}
	}
	return best
}

// syncLinks points each of the session's links at the socket driverLocked's client offers under its
// variable, where that has changed.
//
// Called after anything that can change the choice: a client offering a socket, typing, and a client
// leaving. Cheap when nothing changed, which is nearly every keystroke.
//
// Nothing once the session has ended. Its clients are leaving, and a revive under the same ID can be
// creating a new session over this one, whose links a late detach here would otherwise remove.
func (s *Session) syncLinks() {
	s.linksMu.Lock()
	defer s.linksMu.Unlock()

	type change struct {
		env, path, target string
	}
	var changes []change
	s.mu.Lock()
	if !s.ended {
		driver := s.driverLocked()
		for _, env := range slices.Sorted(maps.Keys(s.links)) {
			l := s.links[env]
			var target string
			if driver != nil {
				target = driver.sockets[env]
			}
			if !l.synced || l.target != target {
				changes = append(changes, change{env, l.path, target})
			}
		}
	}
	s.mu.Unlock()

	for _, c := range changes {
		if err := sshagent.Point(c.path, c.target); err != nil {
			// Left unsynced, so the next keystroke tries again.
			s.log.Warn("pointing a session socket failed", "variable", c.env, "link", c.path,
				"target", c.target, "error", err)
			continue
		}
		s.log.Debug("session socket repointed", "variable", c.env, "link", c.path, "target", c.target)
		s.mu.Lock()
		// The same link, unless something replaced it while this one was being written.
		if l := s.links[c.env]; l != nil && l.path == c.path {
			l.target, l.synced = c.target, true
		}
		s.mu.Unlock()
	}
}

// agentEnv is what a client on another machine records for `cm get-env`: its own variables with
// SSH_AUTH_SOCK naming this session's link, the one agent path on this machine that leads to that client's
// agent and keeps doing so as the session changes hands. Unchanged when the session has no link.
//
// Each forward the client offers is recorded the same way, as the session's link for it. One it does not
// offer is left out, so `cm get-env` unsets it in a shell refreshing from a client without that forward,
// rather than leaving a variable that leads nowhere while this client drives.
func (s *Session) agentEnv(env map[string]string, forwards map[string]string) map[string]string {
	set := make(map[string]string, 1+len(forwards))
	if link := s.linkPath(sshagent.EnvVar); link != "" {
		set[sshagent.EnvVar] = link
	}
	for variable := range forwards {
		if link := s.linkPath(variable); link != "" {
			set[variable] = link
		}
	}
	if len(set) == 0 {
		return env
	}
	out := maps.Clone(env)
	if out == nil {
		out = make(map[string]string, len(set))
	}
	maps.Copy(out, set)
	return out
}
