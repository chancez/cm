package remote

import (
	"reflect"
	"testing"
)

// Exit asks whichever master the dialing reaches, the keyed one included, since an attachment's keyed
// master starts a server on its first dial just as the shared one does.
func TestExitCommand(t *testing.T) {
	target := Target{Host: "work", Port: 2222}
	for _, key := range []string{"", "key"} {
		d := Dialing{ControlDir: "/tmp/cmtest", ControlPersist: DefaultControlPersist, ControlKey: key}
		name, args, ok := target.ExitCommand(d)
		want := []string{
			"-o", "BatchMode=yes",
			"-S", target.controlPath("/tmp/cmtest", key),
			"-O", "exit",
			"-p", "2222",
			"work",
		}
		if !ok || name != "ssh" || !reflect.DeepEqual(args, want) {
			t.Errorf("key %q: ExitCommand() = %q, %q, %v\nwant ssh, %q, true", key, name, args, ok, want)
		}
		if got, want := target.ControlSocket(d), target.controlPath("/tmp/cmtest", key); got != want {
			t.Errorf("key %q: ControlSocket() = %q, want %q", key, got, want)
		}
	}
	if target.controlPath("/tmp/cmtest", "") == target.controlPath("/tmp/cmtest", "key") {
		t.Fatal("a keyed master shares the plain one's path, so this test cannot tell them apart")
	}
}

func TestExitCommandWithoutSharing(t *testing.T) {
	target := Target{Host: "work"}
	for _, d := range []Dialing{
		{ControlDir: "/tmp/cmtest"},
		{ControlPersist: DefaultControlPersist},
	} {
		name, args, ok := target.ExitCommand(d)
		if name != "" || args != nil || ok || target.ControlSocket(d) != "" {
			t.Errorf("with %+v: ExitCommand() = %q, %q, %v, ControlSocket() = %q; want nothing",
				d, name, args, ok, target.ControlSocket(d))
		}
	}
}

// The restart never joins a master, cm's or the user's own, whatever the dialing asks for.
func TestRestartCommand(t *testing.T) {
	target := Target{User: "me", Host: "work", Command: "/opt/cm/bin/cm"}
	name, args := target.RestartCommand(Dialing{
		Command:        []string{"ssh", "-F", "/etc/cm-ssh"},
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
	})
	want := []string{
		"-F", "/etc/cm-ssh",
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"-o", "ControlPath=none",
		"me@work",
		"--", "/opt/cm/bin/cm", "server", "restart",
	}
	if name != "ssh" || !reflect.DeepEqual(args, want) {
		t.Errorf("RestartCommand() = %q, %q\nwant ssh, %q", name, args, want)
	}
}
