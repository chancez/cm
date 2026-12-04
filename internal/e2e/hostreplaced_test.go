package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chancez/cm/internal/paths"
)

// loseSession takes a session away from under its attached client the way losing a host does: the server
// and the shell both die without a word to the client. The server first, so it cannot record the exit and
// tell the client the session ended, which is the ordinary case and not this one.
//
// Waits for the shim to go too, since a shim still serving its socket is one the next server adopts, and
// then the session was not lost at all.
func (e *env) loseSession(name string) {
	e.t.Helper()
	sess, ok := e.session(name)
	if !ok {
		e.t.Fatalf("no session %s to lose", name)
	}
	st := e.cmStatus()
	for _, pid := range []int{int(st.PID), sess.ShellPID} {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			e.t.Fatalf("killing %d: %v", pid, err)
		}
	}
	dirs := paths.Dirs{Runtime: e.runtime, State: e.state}
	e.waitFor("the shim to exit", 30*time.Second, func() bool {
		_, err := os.Stat(dirs.ShimSocket(sess.ID))
		return os.IsNotExist(err)
	})
}

// A window whose host lost its cm state comes back on a session of the same name, as restoring the window
// would, rather than asking the new server for an ID only the old one had, forever.
//
// Real processes because the decision rests on two servers disagreeing about which database they hold, and
// only a real server opening a real file produces that: a unit stub would be asserting its own script.
func TestWindowOnAReplacedServerStartsItsSessionAgain(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)

	c := attachOnPty(t, e, "work")
	c.waitReady()
	c.typeLine("echo BEFORE-LOSS")
	c.waitForOutput("BEFORE-LOSS", 15*time.Second)
	lost := e.sessionID("work")

	e.loseSession("work")
	e.replaceDatabase()

	// Said in the new session, since its screen replaces the old one with nothing else to explain it.
	c.waitForOutput("cm state was replaced", 60*time.Second)
	c.typeLine("echo AFTER-REPLACE")
	c.waitForOutput("AFTER-REPLACE", 60*time.Second)
	if got := e.sessionID("work"); got == lost || got == "" {
		t.Errorf("work is session %q after the database was replaced, want a new one in place of %s", got, lost)
	}
}

// replaceDatabase leaves the host as a recreated one would: a state directory with no database in it. The
// client brings a server back by itself, which then creates a fresh one.
func (e *env) replaceDatabase() {
	e.t.Helper()
	db := paths.Dirs{Runtime: e.runtime, State: e.state}.Database()
	for _, f := range []string{db, db + "-wal", db + "-shm"} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			e.t.Fatalf("removing %s: %v", f, err)
		}
	}
}

// waitForCount blocks until the client's terminal has shown want n times.
func (c *ptyClient) waitForCount(want string, n int, timeout time.Duration) {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Count(c.output(), want) >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.t.Fatalf("timed out waiting for %q %d times on the pty, got %q", want, n, c.output())
}

// A session started again on a recreated host keeps what the window asked for that the new host can give:
// its command runs again, as it would for a restored window, and its space is created there. Its directory,
// which the new host does not have, becomes the home directory, and the session says so.
func TestWindowOnAReplacedServerStartsAgainWithoutItsDirectory(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)
	dir := filepath.Join(e.state, "projects", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	c := attachOnPty(t, e, "--dir", dir, "--space", "proj", "work")
	c.waitReady()
	c.typeLine("echo BEFORE-LOSS")
	c.waitForOutput("BEFORE-LOSS", 15*time.Second)

	e.loseSession("work")
	e.replaceDatabase()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}

	c.waitForOutput("cm state was replaced", 60*time.Second)
	c.waitForOutput("does not exist; starting in ", 15*time.Second)
	c.typeLine("echo AFTER-REPLACE")
	c.waitForOutput("AFTER-REPLACE", 15*time.Second)
	if s, ok := e.session("work"); !ok || s.Space != "proj" {
		t.Errorf("work after the replace = %+v, %v; want it in space proj, which the new server had never seen", s, ok)
	}
}

// A window started with a command runs it again when its session is started again on a recreated host.
func TestWindowOnAReplacedServerRunsItsCommandAgain(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)

	c := attachOnPty(t, e, "work", "--", "/bin/sh", "-c", "echo RAN-$((6*7)); exec /bin/sh")
	c.waitForCount("RAN-42", 1, 15*time.Second)
	c.waitReady()

	e.loseSession("work")
	e.replaceDatabase()
	c.waitForOutput("cm state was replaced", 60*time.Second)
	c.waitForCount("RAN-42", 2, 15*time.Second)
}

// A command that cannot start again, because the recreated host lacks its directory, leaves the window on
// the gone notice saying why, and New session tries again once the directory is back.
func TestWindowOnAReplacedServerWhoseCommandCannotStart(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)
	dir := filepath.Join(e.state, "projects", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	c := attachOnPty(t, e, "--dir", dir, "work", "--", "/bin/sh", "-c", "echo RAN-$((6*7)); exec /bin/sh")
	c.waitForCount("RAN-42", 1, 15*time.Second)
	c.waitReady()

	e.loseSession("work")
	e.replaceDatabase()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	c.waitForOutput("work is gone", 60*time.Second)
	c.waitForOutput("not run", 5*time.Second)
	if _, ok := e.session("work"); ok {
		t.Error("a session named work exists, want none: its command was refused")
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	c.write([]byte("n"))
	c.waitForCount("RAN-42", 2, 15*time.Second)
}

// removeSession attaches a window to work and takes the session away from the server under it, leaving the
// same database without the session's record: what a kill or an exit while the client was away leaves.
// Returns the window, on the gone notice, and the ID it lost.
func removeSession(t *testing.T, e *env, args ...string) (*ptyClient, string) {
	t.Helper()
	c := attachOnPty(t, e, args...)
	c.waitReady()
	c.typeLine("echo BEFORE-LOSS")
	c.waitForOutput("BEFORE-LOSS", 15*time.Second)

	e.loseSession("work")
	id := e.deleteSessionRecord("work")
	c.waitForOutput("work is gone", 60*time.Second)
	return c, id
}

// waitForNewSession waits for a session named name other than old to have a client attached, since keys
// typed before the window is attached again are lost.
func (e *env) waitForNewSession(name, old string) {
	e.t.Helper()
	e.waitFor("a new "+name+" with the window attached", 15*time.Second, func() bool {
		s, ok := e.session(name)
		return ok && s.ID != old && s.Clients == 1
	})
}

// A window whose session was removed from a server that is still the same one stays up on the gone notice,
// and detaching from it ends the window saying why.
func TestWindowWhoseSessionWasRemovedEnds(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)
	c, id := removeSession(t, e, "work")
	if _, ok := e.session("work"); ok {
		t.Error("a session named work exists while the notice is up, want none: nobody asked for one")
	}

	c.write([]byte("d"))
	c.waitExit(15 * time.Second)
	out := c.output()
	if want := "session work (@" + id + ") is gone"; !strings.Contains(out, want) {
		t.Errorf("client output does not say %q:\n%s", want, out)
	}
	if _, ok := e.session("work"); ok {
		t.Error("a session named work exists, want none: the client must not start one on a server that removed it")
	}
}

// New session on the gone notice starts a session under the window's name, in the same window.
func TestWindowWhoseSessionWasRemovedStartsANewOne(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)
	c, id := removeSession(t, e, "work")

	c.write([]byte("n"))
	e.waitForNewSession("work", id)
	c.typeLine("echo AFTER-NEW")
	c.waitForOutput("AFTER-NEW", 15*time.Second)
	if got := e.sessionID("work"); got == id || got == "" {
		t.Errorf("work is session %q after New session, want a new one in place of %s", got, id)
	}
}

// A window attached by ID offers a new session under the name its session went by, since an ID is never
// created again.
func TestWindowAttachedByIDWhoseSessionWasRemovedStartsANewOne(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)
	e.mustRun("attach", "--no-attach", "work")
	c, id := removeSession(t, e, "@"+e.sessionID("work"))
	c.waitForOutput("New session starts work again.", 5*time.Second)

	c.write([]byte("n"))
	e.waitForNewSession("work", id)
	c.typeLine("echo AFTER-NEW")
	c.waitForOutput("AFTER-NEW", 15*time.Second)
	if got := e.sessionID("work"); got == id || got == "" {
		t.Errorf("work is session %q after New session, want a new one in place of %s", got, id)
	}
}
