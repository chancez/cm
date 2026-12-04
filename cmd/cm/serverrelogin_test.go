package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/chancez/cm/internal/remote"
	"github.com/chancez/cm/internal/server"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// Every master is closed before the restart runs, an absent one silently and one that refuses with a
// warning, and the restart goes over a connection of its own whatever happened to them.
func TestRelogin(t *testing.T) {
	target := remote.Target{Host: "dev"}
	shared := remote.Dialing{ControlDir: "/tmp/cmtest", ControlPersist: remote.DefaultControlPersist}
	keyed := shared
	keyed.ControlKey = "key"
	gone := shared
	gone.ControlKey = "gone"

	var calls [][]string
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		call := append([]string{name}, args...)
		calls = append(calls, call)
		joined := strings.Join(call, " ")
		switch {
		case strings.Contains(joined, target.ControlSocket(gone)):
			return []byte("Control socket connect(" + target.ControlSocket(gone) + "): No such file or directory\r\n"),
				errors.New("exit status 255")
		case strings.Contains(joined, target.ControlSocket(keyed)):
			return []byte("Exit request failed\r\n"), errors.New("exit status 255")
		case strings.Contains(joined, "-O exit"):
			return []byte("Exit request sent.\r\n"), nil
		}
		return []byte("server restarted\n"), nil
	}

	var out strings.Builder
	if err := relogin(context.Background(), run, target, []remote.Dialing{shared, keyed, gone}, shared, &out); err != nil {
		t.Fatal(err)
	}

	var want [][]string
	for _, d := range []remote.Dialing{shared, keyed, gone} {
		name, args, _ := target.ExitCommand(d)
		want = append(want, append([]string{name}, args...))
	}
	name, args := target.RestartCommand(shared)
	want = append(want, append([]string{name}, args...))
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("ran\n%q\nwant\n%q", calls, want)
	}

	wantOut := "closed the shared connection " + target.ControlSocket(shared) + "\n" +
		"warning: closing the shared connection " + target.ControlSocket(keyed) + ": Exit request failed\n" +
		"server restarted\n"
	if out.String() != wantOut {
		t.Errorf("printed\n%s\nwant\n%s", out.String(), wantOut)
	}
}

// A restart that fails says what ssh said.
func TestReloginRestartFails(t *testing.T) {
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("zsh:1: command not found: cm\r\n"), errors.New("exit status 127")
	}
	var out strings.Builder
	err := relogin(context.Background(), run, remote.Target{Host: "dev"}, nil, remote.Dialing{}, &out)
	if err == nil || err.Error() != "restarting the server on dev: zsh:1: command not found: cm" {
		t.Errorf("relogin() error = %v", err)
	}
}

func TestPrintStaleLogin(t *testing.T) {
	var out strings.Builder
	err := printStaleLogin(&out, []*serverv1.Finding{
		{Kind: "stale-socket", Session: "x", Detail: "not this"},
		{Kind: server.FindingStaleLogin, Detail: "the server is stale"},
		{Kind: server.FindingStaleLogin, Session: "work", Detail: "this shell is stale"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "server: the server is stale\nwork: this shell is stale\n"; got != want {
		t.Errorf("printStaleLogin() wrote %q, want %q", got, want)
	}
}
