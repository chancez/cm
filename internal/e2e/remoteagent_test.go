package e2e

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// forwardingSSH is fakeSSH with agent forwarding: the far end's SSH_AUTH_SOCK is whatever the calling
// client has in FAKE_FORWARDED_AGENT, which is what sshd gives the command it runs for a connection that
// forwards one. `-G` answers as a config with ForwardAgent yes, so the dialer keys its connection on it.
func forwardingSSH(t *testing.T, far *env) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cmssh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "ssh")
	script := fmt.Sprintf(`#!/bin/sh
for a in "$@"; do
	if [ "$a" = "-G" ]; then printf 'user test\nforwardagent yes\n'; exit 0; fi
done
while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
SSH_AUTH_SOCK="$FAKE_FORWARDED_AGENT" CM_RUNTIME_DIR=%s CM_STATE_DIR=%s CM_CONFIG=/nonexistent.toml exec "$@"
`, far.runtime, far.state)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// namedAgent listens on a unix socket and answers each connection with its name, standing in for one
// laptop's agent. Which one a connection reaches is the whole question.
func namedAgent(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name+".sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen(%s) error = %v", path, err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(name))
			conn.Close()
		}
	}()
	return path
}

// agentProbe connects to $SSH_AUTH_SOCK once at startup and again for every line it reads, afresh each
// time as an ssh client does, and prints which agent answered. A program started once and asked later is
// the case that matters: its environment is fixed for its whole life.
const agentProbe = `
import os, socket, sys
def ask(n):
    try:
        s = socket.socket(socket.AF_UNIX)
        s.connect(os.environ.get("SSH_AUTH_SOCK", "/nonexistent"))
        got = s.recv(64).decode()
        s.close()
    except OSError:
        got = "none"
    print("probe%d=%s." % (n, got), flush=True)
ask(0)
n = 1
for _ in sys.stdin:
    ask(n)
    n += 1
`

// A session on another host reaches the agent of whichever client typed last, from a program started
// before the switch, and has an agent before anything is typed at all.
//
// Two laptops drive one session on a shared host in turn. Before this, the session's shell started with no
// SSH_AUTH_SOCK, because a session created from another machine is sent no sockets, so `git push` in it
// failed from both. End to end because the answer is assembled from four processes: the proxy names the
// forwarded agent, the client offers it, the server points the session's link, and a program inside
// connects through it.
func TestRemoteSessionAgentFollowsTheDriver(t *testing.T) {
	skipIfShort(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not found, which the agent probe is written in")
	}
	far := newEnv(t)
	e := newEnv(t)
	e.writeConfig(fmt.Sprintf(`
[remote.hosts.far]
address = "ssh://far%s"
ssh_command = "%s"
connection_persist = "0"
`, e.bin, forwardingSSH(t, far)))

	agents := shortDir(t)
	laptop, dune := namedAgent(t, agents, "laptop"), namedAgent(t, agents, "dune")
	probe := filepath.Join(agents, "probe.py")
	if err := os.WriteFile(probe, []byte(agentProbe), 0o600); err != nil {
		t.Fatal(err)
	}

	first := attachOnPtyWithEnv(t, e, []string{"FAKE_FORWARDED_AGENT=" + laptop}, "far:work", "--", "python3", probe)
	waitOutput(t, first, "probe0=laptop.")

	second := attachOnPtyWithEnv(t, e, []string{"FAKE_FORWARDED_AGENT=" + dune}, "far:work")
	e.waitFor("both clients on far:work", 15*time.Second, func() bool {
		s, ok := far.session("work")
		return ok && s.Clients == 2
	})

	// Each keystroke makes its window the driver before the program reads it, so each answer is that
	// window's agent.
	second.typeLine("")
	waitOutput(t, second, "probe1=dune.")
	first.typeLine("")
	waitOutput(t, first, "probe2=laptop.")
	second.typeLine("")
	waitOutput(t, second, "probe3=dune.")
}

// waitOutput waits for want to appear on a client's terminal.
func waitOutput(t *testing.T, c *ptyClient, want string) {
	t.Helper()
	deadline := time.Now().Add(scaleTimeout(15 * time.Second))
	for time.Now().Before(deadline) {
		if strings.Contains(c.output(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q, the terminal shows %q", want, c.output())
}

// shortDir is a directory whose socket paths fit darwin's 104-byte limit.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cmag")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}
