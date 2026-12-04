package e2e

import (
	"os"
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
	// The host recreated: a state directory with no database in it. The client brings a server back by
	// itself, which then creates a fresh one.
	db := paths.Dirs{Runtime: e.runtime, State: e.state}.Database()
	for _, f := range []string{db, db + "-wal", db + "-shm"} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			t.Fatalf("removing %s: %v", f, err)
		}
	}

	c.typeLine("echo AFTER-REPLACE")
	c.waitForOutput("AFTER-REPLACE", 60*time.Second)
	if got := e.sessionID("work"); got == lost || got == "" {
		t.Errorf("work is session %q after the database was replaced, want a new one in place of %s", got, lost)
	}
}

// A window whose session was removed from a server that is still the same one ends, and says why.
func TestWindowWhoseSessionWasRemovedEnds(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)

	c := attachOnPty(t, e, "work")
	c.waitReady()
	c.typeLine("echo BEFORE-LOSS")
	c.waitForOutput("BEFORE-LOSS", 15*time.Second)

	e.loseSession("work")
	// The same database, without the session's record: what a kill or an exit while the client was away
	// leaves.
	id := e.deleteSessionRecord("work")

	c.waitExit(60 * time.Second)
	out := c.output()
	if want := "session work (@" + id + ") is gone"; !strings.Contains(out, want) {
		t.Errorf("client output does not say %q:\n%s", want, out)
	}
	if _, ok := e.session("work"); ok {
		t.Error("a session named work exists, want none: the client must not start one on a server that removed it")
	}
}
