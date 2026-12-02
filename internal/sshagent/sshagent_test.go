package sshagent

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// serveName listens on a unix socket and answers every connection with name, standing in for an agent:
// what matters is which one a connection reaches, not what an agent says.
func serveName(t *testing.T, path, name string) {
	t.Helper()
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
			_, _ = conn.Write([]byte(name + "\n"))
			conn.Close()
		}
	}()
}

func reached(t *testing.T, link string) string {
	t.Helper()
	conn, err := net.Dial("unix", link)
	if err != nil {
		return "dial: " + err.Error()
	}
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "read: " + err.Error()
	}
	return line[:len(line)-1]
}

// shortDir is a directory whose socket paths fit the 104-byte limit on darwin, which t.TempDir's does not.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cmagent")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// One path, repointed, reaches whichever agent it was last pointed at, and a connection is all a program
// holding the path ever makes. That is the whole mechanism: a program started before the switch follows it.
func TestPointRepointsALinkConnectionsFollow(t *testing.T) {
	dir := shortDir(t)
	laptop, dune := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	serveName(t, laptop, "laptop")
	serveName(t, dune, "dune")
	link := filepath.Join(dir, "agent-x.sock")

	for _, step := range []struct{ target, want string }{
		{laptop, "laptop"},
		{dune, "dune"},
		{laptop, "laptop"},
	} {
		if err := Point(link, step.target); err != nil {
			t.Fatalf("Point(%s) error = %v", step.target, err)
		}
		if got := reached(t, link); got != step.want {
			t.Errorf("after pointing at %s, a connection reached %q, want %q", step.target, got, step.want)
		}
		if got, err := Target(link); err != nil || got != step.target {
			t.Errorf("Target() = %q, %v, want %q", got, err, step.target)
		}
	}

	// Nothing left beside the link, so a sweep of the directory finds only links.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"a", "agent-x.sock", "b"}; !slices.Equal(names, want) {
		t.Errorf("directory holds %q, want %q", names, want)
	}
}

// No agent removes the link, and removing one that is not there is not an error: a session nobody with an
// agent has driven has never had one.
func TestPointNowhereRemovesTheLink(t *testing.T) {
	dir := shortDir(t)
	link := filepath.Join(dir, "agent-x.sock")
	if err := Point(link, ""); err != nil {
		t.Fatalf("Point(\"\") on no link error = %v", err)
	}
	if err := Point(link, "/tmp/ssh-X/agent.1"); err != nil {
		t.Fatalf("Point() error = %v", err)
	}
	if err := Point(link, ""); err != nil {
		t.Fatalf("Point(\"\") error = %v", err)
	}
	if got, err := Target(link); err != nil || got != "" {
		t.Errorf("Target() = %q, %v, want no link", got, err)
	}
}
