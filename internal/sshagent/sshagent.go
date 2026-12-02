// Package sshagent keeps a session's ssh agent socket pointing at the agent of the client driving it.
//
// A session on another machine has no agent of its own: the one a person means is on the laptop they are
// typing on, and reaches the session's host only as a socket sshd forwards for one ssh connection. Two
// laptops may drive one session in turn, and a program started under one, an editor or a coding agent, has
// its SSH_AUTH_SOCK fixed for its whole life. So the session is given a path that never changes, and what
// changes is where that path leads.
//
// A symlink is enough, because an agent client connects afresh for every request and connect(2) resolves
// the link each time, so a process holding SSH_AUTH_SOCK on the link reaches whichever agent the link names
// at the moment of each request. It also lifts the 104-byte socket path limit off the target, since only the
// link's own path is passed to connect.
package sshagent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// EnvVar is the variable a program finds its agent through.
const EnvVar = "SSH_AUTH_SOCK"

// Point makes link lead to target, replacing whatever was there, so that a connection made at any moment
// reaches either the old agent or the new one and never finds nothing. An empty target removes the link,
// for a session nobody with an agent is driving.
//
// Atomic by rename: a new link is made beside the old one and renamed over it. Removing and re-creating
// instead leaves a window in which an agent request in flight gets ENOENT, and ssh answers that by
// carrying on without an agent, which reads as the key having been refused.
func Point(link, target string) error {
	if target == "" {
		if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("removing agent link %s: %w", link, err)
		}
		return nil
	}
	// The pid keeps two processes from colliding on the temporary name. Within one process the caller
	// serializes, since two writers racing a rename would leave whichever finished last, which is not
	// necessarily the newer decision.
	tmp := filepath.Join(filepath.Dir(link), "."+filepath.Base(link)+"."+strconv.Itoa(os.Getpid()))
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("creating agent link %s: %w", link, err)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replacing agent link %s: %w", link, err)
	}
	return nil
}

// Target reports where a link leads, empty when there is no link.
func Target(link string) (string, error) {
	target, err := os.Readlink(link)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return target, err
}
