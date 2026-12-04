package server

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"

	"github.com/chancez/cm/internal/store"
)

// FindingStaleLogin is the server or a session's shell running with groups this user's login no longer
// gets, or without ones it now does.
const FindingStaleLogin = "stale-login"

// processGroups is one process's supplementary groups, as gids, for checkStaleLogin.
type processGroups struct {
	// session is the label of the session whose shell this is, empty for the server itself.
	session string
	pid     int
	gids    []string
}

// checkStaleLogin reports the server and session shells whose groups differ from what a fresh login gets.
//
// A process's supplementary groups are set once, by the login that starts it, and only root can change
// them. Everything cm runs descends from one login: a session from its server, and a server from whatever
// started it, which against a remote is `cm server proxy --start` on an ssh master that may be hours old.
// So `usermod -aG docker` changes nothing in cm. Observed on an Ubuntu host: a fresh ssh had groups
// 27 988 1001, while the server, restarted after the change, and every session's shim had 27 1001, since
// the restart came through the master opened before it. The symptom was docker refusing its socket, which
// points at docker rather than at cm.
//
// The comparison is with the group database, which is what initgroups gives a fresh login, rather than with
// another process: the server is the process most likely to be stale. A group a PAM module grants on login,
// pam_group for one, is not in the database and would read as a group this process should not have. Linux
// only, since reading another process's groups needs /proc.
func (m *Manager) checkStaleLogin(ctx context.Context) []Finding {
	u, err := user.Current()
	if err != nil {
		return nil
	}
	login, err := u.GroupIds()
	if err != nil {
		return nil
	}
	server, ok := groupsOf(os.Getpid())
	if !ok {
		return nil
	}
	procs := []processGroups{{pid: os.Getpid(), gids: server}}

	records, err := m.store.List(ctx)
	if err != nil {
		return nil
	}
	labels := m.sessionLabels()
	for _, rec := range records {
		if rec.State != store.StateRunning || rec.ShellPID <= 0 {
			continue
		}
		gids, ok := groupsOf(rec.ShellPID)
		if !ok {
			continue
		}
		label := labels[rec.ID]
		if label == "" {
			label = rec.ID
		}
		procs = append(procs, processGroups{session: label, pid: rec.ShellPID, gids: gids})
	}
	return staleLoginFindings(login, procs, groupName)
}

// sessionLabels maps each tracked session's ID to what to call it.
func (m *Manager) sessionLabels() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.sessions))
	for id, sess := range m.sessions {
		out[id] = sess.Label()
	}
	return out
}

// staleLoginFindings compares each process's groups with login's. name renders a gid for a message.
//
// A stale server comes first and says how to replace it, since a session restarted under it inherits the
// same stale groups: the order of the fix is the server, then the sessions.
func staleLoginFindings(login []string, procs []processGroups, name func(gid string) string) []Finding {
	var findings []Finding
	for _, p := range procs {
		missing, extra := diffGroups(login, p.gids)
		if len(missing) == 0 && len(extra) == 0 {
			continue
		}
		var diff []string
		if len(missing) > 0 {
			diff = append(diff, "without "+groupList(missing, name))
		}
		if len(extra) > 0 {
			diff = append(diff, "still with "+groupList(extra, name))
		}
		what := strings.Join(diff, " and ")
		f := Finding{Kind: FindingStaleLogin, Session: p.session, ShellPID: p.pid}
		if p.session == "" {
			f.ShellPID = 0
			f.Detail = fmt.Sprintf(
				"the server (pid %d) runs %s, which a fresh login gets differently, and every session it "+
					"starts inherits that; restart it from a fresh login with `cm --remote HOST server "+
					"restart` from the client machine, or `cm server restart` in a new ssh login here",
				p.pid, what)
		} else {
			f.Detail = fmt.Sprintf(
				"this session's shell (pid %d) runs %s, and a running process keeps the groups it started "+
					"with; once the server is current, `cm shelve %s` then `cm restore %s` starts a new "+
					"shell for a persisted session, and any other needs replacing",
				p.pid, what, p.session, p.session)
		}
		findings = append(findings, f)
	}
	return findings
}

// diffGroups returns the gids in want and not in have, and in have and not in want, each in numeric order.
func diffGroups(want, have []string) (missing, extra []string) {
	for _, g := range want {
		if !slices.Contains(have, g) {
			missing = append(missing, g)
		}
	}
	for _, g := range have {
		if !slices.Contains(want, g) {
			extra = append(extra, g)
		}
	}
	byNumber := func(a, b string) int {
		x, _ := strconv.Atoi(a)
		y, _ := strconv.Atoi(b)
		return x - y
	}
	slices.SortFunc(missing, byNumber)
	slices.SortFunc(extra, byNumber)
	return missing, extra
}

// groupList renders gids as "docker (988), adm (4)".
func groupList(gids []string, name func(gid string) string) string {
	parts := make([]string, len(gids))
	for i, g := range gids {
		if n := name(g); n != "" {
			parts[i] = fmt.Sprintf("%s (%s)", n, g)
		} else {
			parts[i] = g
		}
	}
	return strings.Join(parts, ", ")
}

// groupName is a gid's name, empty when the database has none.
func groupName(gid string) string {
	g, err := user.LookupGroupId(gid)
	if err != nil {
		return ""
	}
	return g.Name
}
