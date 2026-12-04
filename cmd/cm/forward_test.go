package main

import (
	"bytes"
	"context"
	"errors"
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

	err := addForwards(t.Context(), s.run, target, forwardTestDialing, fs)
	want := "forwarding 3000:localhost:3000: mux_client_forward: forwarding request failed: Port forwarding failed\n" +
		"muxclient: master forward request failed"
	if err == nil || err.Error() != want {
		t.Errorf("addForwards() error = %v, want %q", err, want)
	}
	if want := []string{open, first, second}; !reflect.DeepEqual(s.ran, want) {
		t.Errorf("ran %q, want %q", s.ran, want)
	}
}

// A host that cannot be reached asks for no forwards.
func TestAddForwardsStopsWhenTheHostIsUnreachable(t *testing.T) {
	target := remote.Target{Host: "work"}
	open := argv(target.OpenCommand(forwardTestDialing))
	s := &scriptedSSH{answers: map[string]sshAnswer{
		open: {out: "ssh: connect to host work port 22: Operation timed out\n", err: errors.New("exit status 255")},
	}}
	err := addForwards(t.Context(), s.run, target, forwardTestDialing,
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
			want: "cancelling: mux_client_forward: forwarding request failed: port not forwarded\n" +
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
			err := cancelForwards(t.Context(), s.run, target, forwardTestDialing, fs)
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
	if err := addForwards(t.Context(), s.run, target, off, fs); !errors.Is(err, errNoSharing) {
		t.Errorf("addForwards() error = %v, want %v", err, errNoSharing)
	}
	if err := cancelForwards(t.Context(), s.run, target, off, fs); !errors.Is(err, errNoSharing) {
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
