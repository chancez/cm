package server

import (
	"maps"

	"github.com/chancez/cm/internal/sshagent"
)

// setAgentLink gives the session its agent socket. Empty leaves it without one, which is what a test
// session and a runtime directory too deep for a socket path both get.
//
// knownTarget is where the link already leads when the caller just pointed it, so the first sync does not
// rewrite it; empty means unknown, and the first sync writes whatever it decides.
func (s *Session) setAgentLink(link, knownTarget string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agentLink = link
	s.agentTarget = knownTarget
	s.agentSynced = knownTarget != ""
}

// noteClientAgent records the agent socket a client offers and repoints the session's link if that
// changes who it should follow. Read-only clients are recorded and never followed: a follower drives
// nothing, so its agent is not the one the person at the keyboard means.
func (s *Session) noteClientAgent(tok *attachToken, agent string) {
	if tok == nil {
		return
	}
	s.mu.Lock()
	if cs := s.clientSizes[tok]; cs != nil {
		cs.sshAgent = agent
	}
	s.mu.Unlock()
	s.syncAgent()
}

// agentTargetLocked decides which agent the session's link should lead to: the agent of the client that
// typed most recently, or when nobody has typed, of the one that attached most recently. Empty when that
// client offers none.
//
// The driver's agent or nothing, rather than falling through to another client's when the driver has
// none. Falling through would send a `git push` typed on one laptop to the other laptop's agent for
// approval, where nobody is looking. A driver without forwarding gets an error it can see instead.
//
// Reservations count, so the creating client's agent is chosen before its attach completes, which is
// around when the session's shell first prompts. Callers must hold mu.
func (s *Session) agentTargetLocked() string {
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
	if best == nil {
		return ""
	}
	return best.sshAgent
}

// syncAgent points the session's agent link at the agent agentTargetLocked chooses, if that has changed.
//
// Called after anything that can change the choice: a client offering an agent, typing, and a client
// leaving. Cheap when nothing changed, which is nearly every keystroke.
//
// Nothing once the session has ended. Its clients are leaving, and a revive under the same ID can be
// creating a new session over this one, whose link a late detach here would otherwise remove.
func (s *Session) syncAgent() {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()

	s.mu.Lock()
	link, ended := s.agentLink, s.ended
	target := s.agentTargetLocked()
	current := s.agentSynced && target == s.agentTarget
	s.mu.Unlock()
	if link == "" || ended || current {
		return
	}

	if err := sshagent.Point(link, target); err != nil {
		// Left unsynced, so the next keystroke tries again.
		s.log.Warn("pointing the session's agent socket failed", "link", link, "target", target, "error", err)
		return
	}
	s.log.Debug("session agent socket repointed", "link", link, "target", target)
	s.mu.Lock()
	s.agentTarget, s.agentSynced = target, true
	s.mu.Unlock()
}

// agentEnv is what a client on another machine records for `cm get-env`: its own variables with
// SSH_AUTH_SOCK naming this session's link, the one agent path on this machine that leads to that client's
// agent and keeps doing so as the session changes hands. Unchanged when the session has no link.
func (s *Session) agentEnv(env map[string]string) map[string]string {
	s.mu.Lock()
	link := s.agentLink
	s.mu.Unlock()
	if link == "" {
		return env
	}
	out := maps.Clone(env)
	if out == nil {
		out = make(map[string]string, 1)
	}
	out[sshagent.EnvVar] = link
	return out
}
