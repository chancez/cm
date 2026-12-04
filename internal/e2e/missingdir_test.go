package e2e

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A session asked to start in a directory that does not exist gets a shell elsewhere, with a line saying so,
// rather than failing after the shim's ten-second readiness timeout.
func TestAttachWithAMissingDirStartsTheShellElsewhere(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)
	missing := filepath.Join(e.state, "projects", "gone")

	c := attachOnPty(t, e, "--dir", missing, "work")
	// Only the end of the line, since the path is long enough to wrap at 80 columns.
	c.waitForOutput("does not exist; starting in ", 15*time.Second)
	c.waitReady()
	c.typeLine("echo AFTER-FALLBACK")
	c.waitForOutput("AFTER-FALLBACK", 15*time.Second)
	e.mustRun("kill", "work")
}

// A command asked to run in a directory that does not exist is refused, promptly and saying why, rather than
// run somewhere else.
func TestRunWithAMissingDirIsRefused(t *testing.T) {
	skipIfShort(t)
	e := newEnv(t)
	missing := filepath.Join(e.state, "projects", "gone")

	start := time.Now()
	r := e.run("run", "--dir", missing, "--", "/bin/echo", "RAN")
	took := time.Since(start)
	want := "directory " + missing + " does not exist, so the command was not run"
	if r.code == 0 || !strings.Contains(r.stderr, want) || strings.Contains(r.stdout, "RAN") {
		t.Errorf("cm run --dir %s = exit %d, stdout %q, stderr %q; want a failure saying %q",
			missing, r.code, r.stdout, r.stderr, want)
	}
	// The shim's readiness timeout is ten seconds; a refusal made before spawning one takes none of it.
	if took > scaleTimeout(5*time.Second) {
		t.Errorf("cm run took %s to refuse, want it refused before a shim is waited for", took)
	}
}
