package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/chancez/cm/internal/remote"
)

var forwardTestDialing = remote.Dialing{ControlDir: "/tmp/cmtest", ControlPersist: remote.DefaultControlPersist}

// scriptedSSH answers each command by its argv, recording what ran.
type scriptedSSH struct {
	ran     []string
	answers map[string]sshAnswer
}

type sshAnswer struct {
	out string
	err error
}

func (s *scriptedSSH) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	s.ran = append(s.ran, line)
	a := s.answers[line]
	return []byte(a.out), a.err
}

func argv(_ string, args []string, _ bool) string { return strings.Join(args, " ") }

// Every forward is asked for even when one fails, and each failure says which forward and what ssh said.
func TestAddForwardsReportsEachFailure(t *testing.T) {
	target := remote.Target{Host: "work"}
	fs := []remote.LocalForward{
		{Port: 3000, Host: "localhost", HostPort: 3000},
		{Port: 5432, Host: "localhost", HostPort: 5432},
	}
	open := argv(target.OpenCommand(forwardTestDialing))
	first := argv(target.ForwardCommand(forwardTestDialing, fs[0]))
	second := argv(target.ForwardCommand(forwardTestDialing, fs[1]))
	s := &scriptedSSH{answers: map[string]sshAnswer{
		// As ssh really prints it, \r\n and all.
		first: {
			out: "mux_client_forward: forwarding request failed: Port forwarding failed\r\n" +
				"muxclient: master forward request failed\r\n",
			err: errors.New("exit status 255"),
		},
	}}

	rec := testRecord(t)
	err := addForwards(t.Context(), s.run, target, forwardTestDialing, rec, fs)
	want := "forwarding 3000:localhost:3000: mux_client_forward: forwarding request failed: Port forwarding failed\n" +
		"muxclient: master forward request failed"
	if err == nil || err.Error() != want {
		t.Errorf("addForwards() error = %v, want %q", err, want)
	}
	if want := []string{open, first, second}; !reflect.DeepEqual(s.ran, want) {
		t.Errorf("ran %q, want %q", s.ran, want)
	}
	// Only what was set up is recorded, so a cancel by port does not find a forward that never existed.
	if got, want := recorded(t, rec), "5432:localhost:5432\n"; got != want {
		t.Errorf("record = %q, want %q", got, want)
	}
}

func testRecord(t *testing.T) forwardRecord {
	return forwardRecord{path: filepath.Join(t.TempDir(), "ssh-test.forwards")}
}

func recorded(t *testing.T, rec forwardRecord) string {
	t.Helper()
	data, err := os.ReadFile(rec.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// A host that cannot be reached asks for no forwards.
func TestAddForwardsStopsWhenTheHostIsUnreachable(t *testing.T) {
	target := remote.Target{Host: "work"}
	open := argv(target.OpenCommand(forwardTestDialing))
	s := &scriptedSSH{answers: map[string]sshAnswer{
		open: {out: "ssh: connect to host work port 22: Operation timed out\n", err: errors.New("exit status 255")},
	}}
	err := addForwards(t.Context(), s.run, target, forwardTestDialing, forwardRecord{},
		[]remote.LocalForward{{Port: 3000, Host: "localhost", HostPort: 3000}})
	want := "connecting to work: ssh: connect to host work port 22: Operation timed out"
	if err == nil || err.Error() != want {
		t.Errorf("addForwards() error = %v, want %q", err, want)
	}
	if want := []string{open}; !reflect.DeepEqual(s.ran, want) {
		t.Errorf("ran %q, want %q", s.ran, want)
	}
}

// What ssh prints decides a cancel, since a cancel of nothing exits 0.
func TestCancelForwards(t *testing.T) {
	target := remote.Target{Host: "work"}
	fs := []remote.LocalForward{{Port: 3000, Host: "localhost", HostPort: 3000}}
	cancel := argv(target.CancelCommand(forwardTestDialing, fs))
	for _, tc := range []struct {
		name   string
		answer sshAnswer
		want   string
	}{
		{name: "cancelled", answer: sshAnswer{}, want: ""},
		{
			name: "not forwarded",
			answer: sshAnswer{out: "mux_client_forward: forwarding request failed: port not forwarded\n" +
				"muxclient: master cancel forward request failed\n"},
			want: "cancelling 3000:localhost:3000: mux_client_forward: forwarding request failed: port not forwarded\n" +
				"muxclient: master cancel forward request failed",
		},
		{
			name: "no master",
			answer: sshAnswer{
				out: "Control socket connect(/tmp/cmtest/ssh-0): No such file or directory\n",
				err: errors.New("exit status 255"),
			},
			want: "no shared connection to work is open, so nothing is forwarded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &scriptedSSH{answers: map[string]sshAnswer{cancel: tc.answer}}
			err := cancelForwards(t.Context(), s.run, target, forwardTestDialing, forwardRecord{}, fs)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("cancelForwards() error = %q, want %q", got, tc.want)
			}
		})
	}
}

// Without sharing, nothing runs and the error says which setting is why.
func TestForwardsNeedSharing(t *testing.T) {
	target := remote.Target{Host: "work"}
	s := &scriptedSSH{}
	fs := []remote.LocalForward{{Port: 3000, Host: "localhost", HostPort: 3000}}
	off := remote.Dialing{ControlDir: "/tmp/cmtest"}
	if err := addForwards(t.Context(), s.run, target, off, forwardRecord{}, fs); !errors.Is(err, errNoSharing) {
		t.Errorf("addForwards() error = %v, want %v", err, errNoSharing)
	}
	if err := cancelForwards(t.Context(), s.run, target, off, forwardRecord{}, fs); !errors.Is(err, errNoSharing) {
		t.Errorf("cancelForwards() error = %v, want %v", err, errNoSharing)
	}
	if s.ran != nil {
		t.Errorf("ran %q, want nothing", s.ran)
	}
}

func TestPrintForwards(t *testing.T) {
	var buf bytes.Buffer
	printForwards(&buf, "dev", []remote.LocalForward{
		{Port: 3000, Host: "localhost", HostPort: 3000},
		{Port: 5433, Host: "db.internal", HostPort: 5432},
	})
	want := "localhost:3000 -> dev localhost:3000\nlocalhost:5433 -> dev db.internal:5432\n"
	if buf.String() != want {
		t.Errorf("printForwards() = %q, want %q", buf.String(), want)
	}
}

// A bare port cancels what was forwarded to it however it was spelled, since ssh cancels only an exact
// match; a port nothing recorded is the same port on the host, and a longer spec is taken as written.
func TestCancelByLocalPort(t *testing.T) {
	rec := testRecord(t)
	if err := rec.add([]remote.LocalForward{{Port: 8080, Host: "localhost", HostPort: 3000}}); err != nil {
		t.Fatal(err)
	}
	target := remote.Target{Host: "work"}
	s := &scriptedSSH{}
	specs, err := cancelSpecs([]string{"8080", "9000", "7000:db:5432"}, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := cancelForwards(t.Context(), s.run, target, forwardTestDialing, rec, specs); err != nil {
		t.Fatalf("cancelForwards() error = %v", err)
	}
	var want []string
	for _, f := range []remote.LocalForward{
		{Port: 8080, Host: "localhost", HostPort: 3000},
		{Port: 9000, Host: "localhost", HostPort: 9000},
		{Port: 7000, Host: "db", HostPort: 5432},
	} {
		want = append(want, argv(target.CancelCommand(forwardTestDialing, []remote.LocalForward{f})))
	}
	if !reflect.DeepEqual(s.ran, want) {
		t.Errorf("ran %q, want %q", s.ran, want)
	}
	if got := recorded(t, rec); got != "" {
		t.Errorf("record after cancelling = %q, want empty", got)
	}
}

// A later forward to a port replaces the earlier one, as it does on the master, and others are kept.
func TestForwardRecordKeepsTheLatestPerPort(t *testing.T) {
	rec := testRecord(t)
	for _, fs := range [][]remote.LocalForward{
		{{Port: 8080, Host: "localhost", HostPort: 3000}, {Port: 5433, Host: "db", HostPort: 5432}},
		{{Port: 8080, Host: "localhost", HostPort: 4000}},
	} {
		if err := rec.add(fs); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := recorded(t, rec), "5433:db:5432\n8080:localhost:4000\n"; got != want {
		t.Errorf("record = %q, want %q", got, want)
	}
	if err := rec.remove([]int{5433}); err != nil {
		t.Fatal(err)
	}
	got, ok := rec.lookup(8080)
	if want := (remote.LocalForward{Port: 8080, Host: "localhost", HostPort: 4000}); !ok || got != want {
		t.Errorf("lookup(8080) = %+v, %v; want %+v, true", got, ok, want)
	}
	if got, ok := rec.lookup(5433); ok {
		t.Errorf("lookup(5433) = %+v after remove, want none", got)
	}
}

// The zero record does nothing, which is what a test's sharedHold and a host without sharing get.
func TestZeroForwardRecord(t *testing.T) {
	var rec forwardRecord
	if err := rec.add([]remote.LocalForward{{Port: 1, Host: "localhost", HostPort: 1}}); err != nil {
		t.Errorf("add() error = %v", err)
	}
	if _, ok := rec.lookup(1); ok {
		t.Error("lookup() found a forward in the zero record")
	}
}
