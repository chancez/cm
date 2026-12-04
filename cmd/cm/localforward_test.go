package main

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/chancez/cm/internal/remote"
)

// fakeSSH records the ssh commands a sharedHold runs and lets a test end its holder.
type fakeSSH struct {
	mu   sync.Mutex
	ran  []string
	fail map[string]bool
	// exit ends the most recent holder.
	exit chan struct{}
}

func (f *fakeSSH) record(args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(args, " ")
	f.ran = append(f.ran, line)
	return line
}

func (f *fakeSSH) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	if line := f.record(args); f.fail[line] {
		return []byte("Port forwarding failed"), errors.New("exit status 255")
	}
	return nil, nil
}

func (f *fakeSSH) start(_ string, args []string, _ *slog.Logger) (<-chan struct{}, error) {
	f.record(args)
	f.exit = make(chan struct{})
	return f.exit, nil
}

func (f *fakeSSH) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.ran
	f.ran = nil
	return out
}

func newTestHold(f *fakeSSH) *sharedHold {
	return &sharedHold{
		target: remote.Target{Host: "work"},
		dialing: remote.Dialing{
			ControlDir:     "/tmp/cmtest",
			ControlPersist: remote.DefaultControlPersist,
		},
		forwards: []remote.LocalForward{
			{Port: 3000, Host: "localhost", HostPort: 3000},
			{Port: 5432, Host: "localhost", HostPort: 5432},
		},
		log:   slog.New(slog.DiscardHandler),
		run:   f.run,
		start: f.start,
	}
}

// sequence is every command a full establish runs, in order, as the remote package builds them.
func sequence(h *sharedHold) []string {
	join := func(_ string, args []string, _ bool) string { return strings.Join(args, " ") }
	out := []string{join(h.target.OpenCommand(h.dialing))}
	for _, f := range h.forwards {
		out = append(out, join(h.target.ForwardCommand(h.dialing, f)))
	}
	return append(out, join(h.target.HoldCommand(h.dialing)))
}

// Open, then each forward, then hold; nothing more while the hold lasts, and all of it again once it ends,
// which is a master that went with the link and the reconnect that follows.
func TestSharedHoldOpensForwardsAndHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeSSH{}
		h := newTestHold(f)
		want := sequence(h)

		h.ensure()
		synctest.Wait()
		if got := f.took(); !reflect.DeepEqual(got, want) {
			t.Fatalf("first ensure ran %q, want %q", got, want)
		}

		h.ensure()
		synctest.Wait()
		if got := f.took(); got != nil {
			t.Fatalf("ensure while held ran %q, want nothing", got)
		}

		close(f.exit)
		synctest.Wait()
		h.ensure()
		synctest.Wait()
		if got := f.took(); !reflect.DeepEqual(got, want) {
			t.Errorf("ensure after the hold ended ran %q, want %q", got, want)
		}
		close(f.exit)
	})
}

// A port taken here costs that forward only; the rest are asked for and the master is still held.
func TestSharedHoldSurvivesAForwardFailing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeSSH{}
		h := newTestHold(f)
		h.record = testRecord(t)
		f.fail = map[string]bool{sequence(h)[1]: true}
		h.ensure()
		synctest.Wait()
		want := sequence(h)
		if got := f.took(); !reflect.DeepEqual(got, want) {
			t.Errorf("ran %q, want %q", got, want)
		}
		// The forward that was set up is recorded and the refused one is not.
		if got, want := recorded(t, h.record), "5432:localhost:5432\n"; got != want {
			t.Errorf("record = %q, want %q", got, want)
		}
		close(f.exit)
	})
}

// A master that cannot be opened, a host that is down, leaves nothing running, and the next dial tries again.
func TestSharedHoldRetriesAfterTheOpenFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeSSH{}
		h := newTestHold(f)
		f.fail = map[string]bool{sequence(h)[0]: true}
		h.ensure()
		synctest.Wait()
		if got, want := f.took(), sequence(h)[:1]; !reflect.DeepEqual(got, want) {
			t.Fatalf("ran %q, want %q", got, want)
		}

		f.fail = nil
		h.ensure()
		synctest.Wait()
		want := sequence(h)
		if got := f.took(); !reflect.DeepEqual(got, want) {
			t.Errorf("retry ran %q, want %q", got, want)
		}
		close(f.exit)
	})
}

// The short ssh commands run in a session of their own, since the master an opener starts stays in it and a
// window's session is hung up when the window closes. A session leader leads its process group, so the
// child's group is its own pid rather than this process's group.
func TestRunSSHLeavesTheCallersSession(t *testing.T) {
	out, err := runSSH(t.Context(), "/bin/sh", "-c", "ps -o pid= -o pgid= -p $$")
	if err != nil {
		t.Fatalf("runSSH() error = %v, output %q", err, out)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 || fields[0] != fields[1] {
		t.Errorf("child pid and process group = %q, want the child leading its own group", fields)
	}
}
