package remote

import (
	"reflect"
	"testing"
)

func TestParseLocalForward(t *testing.T) {
	tests := []struct {
		in      string
		want    LocalForward
		wantErr bool
	}{
		// A bare port is the same port on the far end's own localhost, which is what a dev server is on.
		{in: "3000", want: LocalForward{Port: 3000, Host: "localhost", HostPort: 3000}},
		{in: "5433:db.internal:5432", want: LocalForward{Port: 5433, Host: "db.internal", HostPort: 5432}},

		{in: "", wantErr: true},
		{in: "http", wantErr: true},
		{in: "0", wantErr: true},
		{in: "70000", wantErr: true},
		// A different port on the far end's own localhost, the common case after the bare port.
		{in: "8080:3000", want: LocalForward{Port: 8080, Host: "localhost", HostPort: 3000}},
		{in: "8080:", wantErr: true},
		{in: ":3000", wantErr: true},
		{in: "3000::3000", wantErr: true},
		{in: "3000:localhost:x", wantErr: true},
		// A bind address is not taken. See ParseLocalForward.
		{in: "0.0.0.0:3000:localhost:3000", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseLocalForward(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseLocalForward(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ParseLocalForward(%q) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}

// A forward renders in full whichever way it was written, so a cancel spells it the way the add did.
func TestLocalForwardString(t *testing.T) {
	f, err := ParseLocalForward("3000")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := f.String(), "3000:localhost:3000"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}

var testLocalForwards = []LocalForward{
	{Port: 3000, Host: "localhost", HostPort: 3000},
	{Port: 5433, Host: "db.internal", HostPort: 5432},
}

// Opening is a session that ends at once, on the plain shared connection whatever key or dedication an
// attachment's own connection has, and carries no forwards, so losing a race to open the master binds nothing.
func TestOpenCommand(t *testing.T) {
	target := Target{User: "me", Host: "work", Port: 2222}
	name, args, ok := target.OpenCommand(Dialing{
		Command:        []string{"ssh", "-F", "/etc/cm-ssh"},
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
		ControlKey:     "key",
		Dedicated:      true,
	})
	want := []string{
		"-F", "/etc/cm-ssh",
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + target.ControlPath("/tmp/cmtest"),
		"-o", "ControlPersist=60",
		"-p", "2222",
		"me@work",
		"--", "true",
	}
	if !ok || name != "ssh" || !reflect.DeepEqual(args, want) {
		t.Errorf("OpenCommand() = %q, %q, %v\nwant ssh, %q, true", name, args, ok, want)
	}
}

// A holder joins the master and never becomes one.
func TestHoldCommand(t *testing.T) {
	target := Target{Host: "work"}
	name, args, ok := target.HoldCommand(Dialing{
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
	})
	want := []string{
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=" + target.ControlPath("/tmp/cmtest"),
		"work",
		"--", "cat",
	}
	if !ok || name != "ssh" || !reflect.DeepEqual(args, want) {
		t.Errorf("HoldCommand() = %q, %q, %v\nwant ssh, %q, true", name, args, ok, want)
	}
}

func TestForwardCommand(t *testing.T) {
	target := Target{Host: "work", Port: 2222}
	name, args, ok := target.ForwardCommand(Dialing{
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
	}, testLocalForwards[1])
	want := []string{
		"-o", "BatchMode=yes",
		"-S", target.ControlPath("/tmp/cmtest"),
		"-O", "forward",
		"-L", "5433:db.internal:5432",
		"-p", "2222",
		"work",
	}
	if !ok || name != "ssh" || !reflect.DeepEqual(args, want) {
		t.Errorf("ForwardCommand() = %q, %q, %v\nwant ssh, %q, true", name, args, ok, want)
	}
}

func TestCancelCommand(t *testing.T) {
	target := Target{Host: "work"}
	name, args, ok := target.CancelCommand(Dialing{
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
	}, testLocalForwards)
	want := []string{
		"-o", "BatchMode=yes",
		"-S", target.ControlPath("/tmp/cmtest"),
		"-O", "cancel",
		"-L", "3000:localhost:3000",
		"-L", "5433:db.internal:5432",
		"work",
	}
	if !ok || name != "ssh" || !reflect.DeepEqual(args, want) {
		t.Errorf("CancelCommand() = %q, %q, %v\nwant ssh, %q, true", name, args, ok, want)
	}
}

// Without a shared connection there is nowhere for a forward to live, and nothing is run.
func TestLocalForwardCommandsWithoutSharing(t *testing.T) {
	target := Target{Host: "work"}
	type result struct {
		name string
		args []string
		ok   bool
	}
	for _, d := range []Dialing{
		{ControlDir: "/tmp/cmtest"},
		{ControlPersist: DefaultControlPersist},
	} {
		var got []result
		add := func(name string, args []string, ok bool) { got = append(got, result{name, args, ok}) }
		add(target.OpenCommand(d))
		add(target.HoldCommand(d))
		add(target.ForwardCommand(d, testLocalForwards[0]))
		add(target.CancelCommand(d, testLocalForwards))
		if want := make([]result, 4); !reflect.DeepEqual(got, want) {
			t.Errorf("with %+v: got %+v, want %+v", d, got, want)
		}
	}
}
