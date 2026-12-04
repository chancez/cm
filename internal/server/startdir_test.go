package server

import (
	"path/filepath"
	"reflect"
	"testing"
)

// A new session asked for a directory that is not there starts its shell in the home directory with a line
// saying so, and refuses a command, rather than failing the shim's chdir and waiting out its readiness
// timeout.
//
// The regression: a window started again on a recreated remote host asked for the project directory kspaces
// had passed, which the new host did not have, and every attempt waited ten seconds and failed with "shim
// did not become ready".
func TestStartDir(t *testing.T) {
	home := t.TempDir()
	missing := filepath.Join(home, "projects", "gone")
	type decided struct {
		dir, notice string
		err         error
	}
	tests := []struct {
		name    string
		dir     string
		home    string
		command bool
		want    decided
	}{
		{name: "not asked", home: home, want: decided{}},
		{name: "exists", dir: home, home: home, want: decided{dir: home}},
		{
			name: "missing, a shell", dir: missing, home: home,
			want: decided{dir: home, notice: "cm: " + missing + " does not exist; starting in " + home},
		},
		{
			name: "missing, a command", dir: missing, home: home, command: true,
			want: decided{err: &DirMissingError{Dir: missing}},
		},
		{
			name: "missing, and so is home", dir: missing, home: filepath.Join(home, "nohome"),
			want: decided{dir: "/", notice: "cm: " + missing + " does not exist; starting in /"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got decided
			got.dir, got.notice, got.err = startDir(tt.dir, tt.home, tt.command)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("startDir(%q, %q, %v) = %+v, want %+v", tt.dir, tt.home, tt.command, got, tt.want)
			}
		})
	}
}

// What counts as a command for startDir: anything but the shell and the hold a restore runs in place of one.
func TestRunsCommand(t *testing.T) {
	typed := &typedCommand{argv: []string{"make"}}
	got := []bool{
		runsCommand(nil, nil),
		runsCommand([]string{holdCommand}, nil),
		runsCommand([]string{"make"}, nil),
		runsCommand(nil, typed),
	}
	if want := []bool{false, false, true, true}; !reflect.DeepEqual(got, want) {
		t.Errorf("runsCommand(shell, hold, command, typed) = %v, want %v", got, want)
	}
}
