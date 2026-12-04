package remote

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    Target
		wantErr bool
	}{
		{name: "host", in: "ssh://work", want: Target{Host: "work"}},
		{name: "user and host", in: "ssh://chancez@work", want: Target{User: "chancez", Host: "work"}},
		{name: "port", in: "ssh://work:2222", want: Target{Host: "work", Port: 2222}},
		{
			name: "everything",
			in:   "ssh://chancez@work:2222/usr/local/bin/cm",
			want: Target{User: "chancez", Host: "work", Port: 2222, Command: "/usr/local/bin/cm"},
		},
		// The bare form ssh itself takes, because an ssh alias is what a user types everywhere else.
		{name: "bare host", in: "work", want: Target{Host: "work"}},
		{name: "bare user and host", in: "chancez@work", want: Target{User: "chancez", Host: "work"}},
		{name: "bare with port", in: "work:2222", want: Target{Host: "work", Port: 2222}},
		// A hostname is not resolved here, so an alias survives: the user's ssh config knows it and a
		// listing should show what they typed.
		{name: "an alias is kept", in: "ssh://prod-jump", want: Target{Host: "prod-jump"}},

		// A typo'd scheme is a refusal rather than a hostname nothing can resolve.
		{name: "wrong scheme", in: "sssh://work", wantErr: true},
		{name: "another scheme", in: "docker://work", wantErr: true},
		// A password would be in every shell history and in ps, and ssh would not use it.
		{name: "password", in: "ssh://chancez:hunter2@work", wantErr: true},
		{name: "no host", in: "ssh://", wantErr: true},
		{name: "empty", in: "", wantErr: true},
		{name: "only a user", in: "chancez@", wantErr: true},
		{name: "no user", in: "@work", wantErr: true},
		{name: "port is not a number", in: "ssh://work:http", wantErr: true},
		{name: "port out of range", in: "ssh://work:99999", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Parse(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Parse(%q) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}

// A target renders back to something Parse accepts, which `cm switch` depends on: a switch re-execs the
// client as `cm attach @<id>`, and a remote one has to stay pointed at the same host.
func TestStringRoundTrips(t *testing.T) {
	for _, in := range []string{
		"ssh://work",
		"ssh://chancez@work",
		"ssh://work:2222",
		"ssh://chancez@work:2222/usr/local/bin/cm",
	} {
		t.Run(in, func(t *testing.T) {
			first, err := Parse(in)
			if err != nil {
				t.Fatalf("Parse(%q) error = %v, want nil", in, err)
			}
			if got := first.String(); got != in {
				t.Errorf("String() = %q, want %q", got, in)
			}
			again, err := Parse(first.String())
			if err != nil {
				t.Fatalf("Parse(%q) error = %v, want nil", first.String(), err)
			}
			if !reflect.DeepEqual(again, first) {
				t.Errorf("parsing the rendering gave %+v, want %+v", again, first)
			}
		})
	}
}

// The whole argv, because every option in it is there for a failure it prevents and dropping one would
// still connect on a good day: no pty so the line discipline cannot rewrite the protocol's newlines, no
// escape character so a "\n~." inside a message cannot kill the link, BatchMode so a passphrase prompt
// cannot land on a terminal a client is painting, keepalives so a dropped link is an error rather than
// a hang, and a connect timeout so a host that is down fails one attempt rather than holding it.
func TestProxyCommand(t *testing.T) {
	want := []string{
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"chancez@work",
		"--", "cm", "server", "proxy",
	}

	target, err := Parse("ssh://chancez@work")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	name, args := target.ProxyCommand(Dialing{})
	if name != "ssh" {
		t.Errorf("program = %q, want %q", name, "ssh")
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

func TestProxyCommandWithEverything(t *testing.T) {
	want := []string{
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"-p", "2222",
		"work",
		"--", "/usr/local/bin/cm", "server", "proxy", "--start",
	}

	target, err := Parse("ssh://work:2222/usr/local/bin/cm")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	_, args := target.ProxyCommand(Dialing{Start: true})
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

// One shared connection per target, so every cm command after the first is cheap. Measured on loopback at
// 120 to 150ms for a fresh connection against 10 to 30ms through an existing one, which is the difference
// between a remote being usable and merely possible.
func TestProxyCommandSharesAConnection(t *testing.T) {
	target, err := Parse("ssh://work")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	_, args := target.ProxyCommand(Dialing{ControlDir: "/tmp/cmtest", ControlPersist: DefaultControlPersist})

	joined := strings.Join(args, " ")
	for _, want := range []string{
		"ControlMaster=auto",
		"ControlPath=/tmp/cmtest/ssh-",
		"ControlPersist=60",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q do not ask for %q", joined, want)
		}
	}
}

// Two targets that differ at all get their own connection, so a command meant for one host cannot ride a
// connection to another. The port is the case worth asserting: same host, different server.
func TestControlPathDistinguishesTargets(t *testing.T) {
	paths := map[string]string{}
	for _, ref := range []string{
		"ssh://work",
		"ssh://work:2222",
		"ssh://other@work",
		"ssh://elsewhere",
	} {
		target, err := Parse(ref)
		if err != nil {
			t.Fatalf("Parse(%q) error = %v, want nil", ref, err)
		}
		path := target.ControlPath("/tmp/cmtest")
		if path == "" {
			t.Fatalf("ControlPath() for %q is empty, so multiplexing is off for a path that fits", ref)
		}
		if other, clash := paths[path]; clash {
			t.Errorf("%q and %q share the control socket %q", ref, other, path)
		}
		paths[path] = ref
	}
}

// A directory that would overflow the socket limit turns multiplexing off rather than producing a path that
// fails at bind with an opaque EINVAL. The same hazard is why cm does not use ssh's own %C token.
func TestControlPathRefusesAPathThatWouldNotBind(t *testing.T) {
	target, err := Parse("ssh://work")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	deep := "/" + strings.Repeat("d", 100)
	if got := target.ControlPath(deep); got != "" {
		t.Errorf("ControlPath(%d-byte dir) = %q, want empty", len(deep), got)
	}
	if got := target.ControlPath(""); got != "" {
		t.Errorf("ControlPath(\"\") = %q, want empty", got)
	}
}

// A configured command replaces ssh and keeps cm's options, since those are what make the byte stream
// survive: a wrapper is expected to be ssh-compatible, and one that is not fails at the banner rather than
// corrupting a session.
func TestProxyCommandHonorsAConfiguredCommand(t *testing.T) {
	target, err := Parse("ssh://work")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}

	name, args := target.ProxyCommand(Dialing{Command: []string{"kitten", "ssh"}})
	if name != "kitten" {
		t.Errorf("program = %q, want %q", name, "kitten")
	}
	want := []string{
		"ssh",
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"work",
		"--", "cm", "server", "proxy",
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

// And the suggestion a refusal prints uses it too, so a copied command matches how cm itself connects.
func TestSuggestionHonorsAConfiguredCommand(t *testing.T) {
	target, err := Parse("ssh://work")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	got := target.Suggestion([]string{"kitten", "ssh"}, "doctor")
	want := "kitten ssh work cm doctor"
	if got != want {
		t.Errorf("Suggestion() = %q, want %q", got, want)
	}
}

// A zero persist shares nothing, which is the switch as well as the duration: a host where ControlMaster is
// unwelcome and a host where a minute is too short are one setting at different values.
func TestProxyCommandWithoutSharing(t *testing.T) {
	target, err := Parse("ssh://work")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	for _, d := range []Dialing{
		// Asked for no sharing, with somewhere to put a socket.
		{ControlDir: "/tmp/cmtest", ControlPersist: 0},
		// Asked for sharing, with nowhere to put one: the caller could not make the directory.
		{ControlDir: "", ControlPersist: DefaultControlPersist},
	} {
		_, args := target.ProxyCommand(d)
		if joined := strings.Join(args, " "); strings.Contains(joined, "Control") {
			t.Errorf("args %q ask for a shared connection, want none for %+v", joined, d)
		}
	}
}

func TestValidateName(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{name: "server", ok: true},
		{name: "white.lan", ok: true},
		{name: "desk-2_b", ok: true},
		{name: strings.Repeat("a", MaxNameLen), ok: true},
		{name: strings.Repeat("a", MaxNameLen+1)},
		{name: ""},
		{name: "."},
		{name: ".."},
		{name: "a:b"},
		{name: "@a7k2m9x4"},
		{name: "user@host"},
		{name: "ssh://host"},
		{name: "\x1b]0;x\a"},
	} {
		err := ValidateName(tc.name)
		if (err == nil) != tc.ok {
			t.Errorf("ValidateName(%q) = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestSplitRef(t *testing.T) {
	type split struct {
		host, rest string
		ok         bool
	}
	for _, tc := range []struct {
		ref  string
		want split
	}{
		{ref: "server:@a7k2m9x4", want: split{"server", "@a7k2m9x4", true}},
		{ref: "server:work", want: split{"server", "work", true}},
		{ref: "work", want: split{"work", "", false}},
		{ref: "@a7k2m9x4", want: split{"@a7k2m9x4", "", false}},
		// Split at the first ':', so the rest fails as a session reference rather than naming a third host.
		{ref: "a:b:c", want: split{"a", "b:c", true}},
	} {
		host, rest, ok := SplitRef(tc.ref)
		if got := (split{host, rest, ok}); got != tc.want {
			t.Errorf("SplitRef(%q) = %+v, want %+v", tc.ref, got, tc.want)
		}
	}
}

// A connection that needs an agent asks the proxy to name it, through env(1) so a proxy predating the
// variable ignores it, and gets a master of its own when a key is given. The whole argv, since where the
// env lands relative to the -- is the part that can be wrong: before it, ssh reads it as a hostname.
func TestProxyCommandForAnAgent(t *testing.T) {
	target, err := Parse("ssh://work")
	if err != nil {
		t.Fatalf("Parse() error = %v, want nil", err)
	}
	_, args := target.ProxyCommand(Dialing{
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
		ControlKey:     "forwardagent yes",
		ReportAgent:    true,
	})
	want := []string{
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + target.controlPath("/tmp/cmtest", "forwardagent yes"),
		"-o", "ControlPersist=60",
		"work",
		"--", "env", "CM_REPORT_AGENT=1", "cm", "server", "proxy",
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

// A key is a different master, which is the whole point: a master opened under one ssh configuration must
// not be reused under another, or a ForwardAgent added later never takes effect.
func TestControlKeyDistinguishesMasters(t *testing.T) {
	target := Target{Host: "work"}
	plain := target.ControlPath("/tmp/cmtest")
	yes := target.controlPath("/tmp/cmtest", "forwardagent yes")
	no := target.controlPath("/tmp/cmtest", "forwardagent no")
	if plain == yes || plain == no || yes == no {
		t.Errorf("control paths collide: plain %q, yes %q, no %q", plain, yes, no)
	}
	// And no key is the path a connection already had, so existing masters are still found.
	if got := target.controlPath("/tmp/cmtest", ""); got != plain {
		t.Errorf("controlPath(dir, \"\") = %q, want %q", got, plain)
	}
}

// A dedicated connection refuses every master, the user's own included, which a missing ControlDir does not.
func TestProxyCommandDedicated(t *testing.T) {
	target := Target{Host: "work"}
	_, args := target.ProxyCommand(Dialing{
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
		Dedicated:      true,
	})
	want := []string{
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"-o", "ControlPath=none",
		"work",
		"--", "cm", "server", "proxy",
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

func TestConfigCommand(t *testing.T) {
	tests := []struct {
		name     string
		target   Target
		command  []string
		wantName string
		wantArgs []string
		wantOK   bool
	}{
		{
			name:     "plain ssh",
			target:   Target{User: "chancez", Host: "work", Port: 2222},
			wantName: "ssh",
			wantArgs: []string{"-G", "-p", "2222", "chancez@work"},
			wantOK:   true,
		},
		{
			name:     "ssh with its own options",
			target:   Target{Host: "work"},
			command:  []string{"/usr/bin/ssh", "-F", "/tmp/cfg"},
			wantName: "/usr/bin/ssh",
			wantArgs: []string{"-F", "/tmp/cfg", "-G", "work"},
			wantOK:   true,
		},
		// Not asked, because `kitten ssh -G` may connect rather than print.
		{name: "a wrapper", target: Target{Host: "work"}, command: []string{"kitten", "ssh"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, args, ok := tt.target.ConfigCommand(Dialing{Command: tt.command})
			if name != tt.wantName || !reflect.DeepEqual(args, tt.wantArgs) || ok != tt.wantOK {
				t.Errorf("ConfigCommand() = %q, %q, %v, want %q, %q, %v",
					name, args, ok, tt.wantName, tt.wantArgs, tt.wantOK)
			}
		})
	}
}

// A forward travels as -R on a connection of its own, never through a master, which would set it up for its
// own lifetime rather than this connection's. A forward failing must not end the connection either.
func TestProxyCommandWithForwards(t *testing.T) {
	target := Target{Host: "work"}
	_, args := target.ProxyCommand(Dialing{
		ControlDir:     "/tmp/cmtest",
		ControlPersist: DefaultControlPersist,
		ControlKey:     "key",
		Forwards: []Forward{
			{Remote: "/tmp/cm-fwd-a.sock", Local: "/Users/me/.fnox/forward.sock"},
			{Remote: "/tmp/cm-fwd-b.sock", Local: "/Users/me/.gnupg/S.gpg-agent.extra"},
		},
	})
	want := []string{
		"-T",
		"-e", "none",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
		"-o", "ExitOnForwardFailure=no",
		"-R", "/tmp/cm-fwd-a.sock:/Users/me/.fnox/forward.sock",
		"-R", "/tmp/cm-fwd-b.sock:/Users/me/.gnupg/S.gpg-agent.extra",
		"-o", "ControlPath=none",
		"work",
		"--", "cm", "server", "proxy",
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args =\n%q\nwant\n%q", args, want)
	}
}

// Each call names a different path, since sshd will not bind one it left behind, and every path fits a unix
// socket with room for a long one on the far end.
func TestForwardPath(t *testing.T) {
	a, b := ForwardPath(), ForwardPath()
	if a == b {
		t.Errorf("ForwardPath() returned %q twice", a)
	}
	if !regexp.MustCompile(`^/tmp/cm-fwd-[A-Z2-7]{16}\.sock$`).MatchString(a) {
		t.Errorf("ForwardPath() = %q, want /tmp/cm-fwd-<16 base32>.sock", a)
	}
}
