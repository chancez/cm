package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/chancez/cm/internal/client"
	"github.com/chancez/cm/internal/config"
	"github.com/chancez/cm/internal/remote"
	"github.com/chancez/cm/internal/sessionenv"
)

// runnableCommands returns every command a user can invoke, keyed as the remote lists key them.
func runnableCommands(t *testing.T) map[string]*cobra.Command {
	t.Helper()

	found := map[string]*cobra.Command{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.RunE != nil || c.Run != nil {
			found[commandKey(c)] = c
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(newRootCommand())
	return found
}

// Every command is classified, so the next one added cannot silently answer about the wrong machine.
//
// This is the guard that matters, and it is modelled on TestNoSelfExportedVariableBindsToAFlag for the same
// reason: the lists are easy to keep right and easy to forget. A command that reads local files and is in
// neither list would, under --remote, report about the local machine while the user asked about another,
// which looks like it worked. Refusing is loud and harmless by comparison, so an unclassified command fails
// here rather than shipping.
func TestEveryCommandIsClassifiedForRemote(t *testing.T) {
	for name := range runnableCommands(t) {
		if machineLocal[name] {
			continue
		}
		if _, pending := remotePending[name]; pending {
			continue
		}
		// Reaching here is the claim that the command works against a server on another machine, which
		// holds for anything that only talks RPC. If it is not one of those, add it to machineLocal with
		// the reason, or to remotePending until it is wired.
		if !remoteCapable[name] {
			t.Errorf("`cm %s` is in none of machineLocal, remotePending, or remoteCapable; "+
				"classify it, or --remote will answer about the wrong machine", name)
		}
	}
}

// And nothing is classified twice, since the two refusals say different things and a command in both would
// get whichever the code happened to check first.
func TestNoCommandIsClassifiedTwice(t *testing.T) {
	for name := range machineLocal {
		if _, pending := remotePending[name]; pending {
			t.Errorf("`cm %s` is both machine-local and remote-pending", name)
		}
		if remoteCapable[name] {
			t.Errorf("`cm %s` is both machine-local and remote-capable", name)
		}
	}
	for name := range remotePending {
		if remoteCapable[name] {
			t.Errorf("`cm %s` is both remote-pending and remote-capable", name)
		}
	}
}

// Every classified command actually exists, so a renamed or deleted command does not leave an entry that
// silently stops applying.
func TestClassificationsNameRealCommands(t *testing.T) {
	commands := runnableCommands(t)
	for _, list := range []map[string]bool{machineLocal, remoteCapable} {
		for name := range list {
			if _, ok := commands[name]; !ok {
				t.Errorf("`cm %s` is classified for --remote but is not a command", name)
			}
		}
	}
	for name := range remotePending {
		if _, ok := commands[name]; !ok {
			t.Errorf("`cm %s` is classified for --remote but is not a command", name)
		}
	}
}

// A machine-local command refuses and says where to get the answer, because a refusal that does not is only
// half of one.
func TestMachineLocalCommandRefusesARemote(t *testing.T) {
	commands := runnableCommands(t)
	cmd, ok := commands["logs shim"]
	if !ok {
		t.Fatal("`cm logs shim` is missing, so this test is asserting nothing")
	}

	g := &globals{remote: "ssh://work:2222/opt/cm"}
	err := g.checkRemote(cmd, []string{"build"})
	if err == nil {
		t.Fatal("checkRemote() = nil, want a refusal")
	}
	// The whole suggestion, since each part of it is a way the message can be wrong: the port, the remote's
	// own cm, and both words of the subcommand.
	want := "ssh -p 2222 work /opt/cm logs shim build"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not suggest %q", err, want)
	}
}

// The not-wired-yet refusal still works, tested by putting something in the list rather than by relying on
// an entry being there: remotePending is empty now that attach and tui are wired, and a test over an empty
// map would pass while proving nothing. The mechanism has to keep working for the next entry.
func TestPendingCommandSaysItIsNotWiredYet(t *testing.T) {
	commands := runnableCommands(t)
	cmd, ok := commands["list"]
	if !ok {
		t.Fatal("`cm list` is missing, so this test is asserting nothing")
	}

	remotePending["list"] = []string{"-t"}
	t.Cleanup(func() { delete(remotePending, "list") })

	g := &globals{remote: "ssh://work"}
	err := g.checkRemote(cmd, []string{"build"})
	if err == nil {
		t.Fatal("checkRemote() = nil, want a refusal")
	}
	if !strings.Contains(err.Error(), "yet") {
		t.Errorf("error %q does not say this is not wired yet", err)
	}
	// -t, because a pending command is one that would be interactive, and ssh allocates no pty for a
	// command. Without it the suggestion fails in a way that looks like cm's fault.
	if !strings.Contains(err.Error(), "ssh -t work cm list build") {
		t.Errorf("error %q does not suggest an ssh with a terminal", err)
	}
}

// A remote-capable command is allowed through, which is the other half of the guard: a check that only ever
// refused would pass every test above while making --remote useless.
func TestRemoteCapableCommandIsAllowed(t *testing.T) {
	commands := runnableCommands(t)
	for _, name := range []string{"list", "kill", "send", "wait", "tag", "server stop", "attach", "tui"} {
		cmd, ok := commands[name]
		if !ok {
			t.Fatalf("`cm %s` is missing, so this test is asserting nothing", name)
		}
		g := &globals{remote: "ssh://work"}
		if err := g.checkRemote(cmd, nil); err != nil {
			t.Errorf("checkRemote(%s) = %v, want nil", name, err)
		}
	}
}

// A malformed remote is reported as that, whichever command was typed, rather than as a refusal about the
// command or as a connection failure later.
func TestCheckRemoteReportsAMalformedRemote(t *testing.T) {
	commands := runnableCommands(t)
	for _, name := range []string{"list", "doctor", "attach"} {
		g := &globals{remote: "http://work"}
		err := g.checkRemote(commands[name], nil)
		if err == nil {
			t.Fatalf("checkRemote(%s) = nil, want an error", name)
		}
		if !strings.Contains(err.Error(), "ssh://") {
			t.Errorf("error for %s is %q, which does not say what a remote looks like", name, err)
		}
	}
}

// Without a remote, nothing is refused. The local behavior of every command is unchanged by this flag
// existing, which is the property the whole change rests on.
func TestNothingIsRefusedWithoutARemote(t *testing.T) {
	g := &globals{}
	for name, cmd := range runnableCommands(t) {
		if err := g.checkRemote(cmd, nil); err != nil {
			t.Errorf("checkRemote(%s) with no remote = %v, want nil", name, err)
		}
	}
}

// The variable --remote reads must never be inherited by a session, or every cm command inside a remote
// session hops out again: to a third host, or into a session inside a session when the remote is this
// machine. bindEnv deriving it from the flag is wanted; a shell keeping it is not.
func TestRemoteIsNotInheritedByASession(t *testing.T) {
	if remoteEnvVar != "CM_REMOTE" {
		t.Fatalf("remoteEnvVar = %q, so the NoInherit entry below no longer matches", remoteEnvVar)
	}
	got := sessionenv.Inherit([]string{remoteEnvVar + "=ssh://work", "TERM=xterm-kitty"})
	want := []string{"TERM=xterm-kitty"}
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("Inherit() = %q, want %q", got, want)
	}
}

// And it stays bindable from the environment, which is the point of having it as a variable: a window can be
// pointed at a host once. This is the half that TestNoSelfExportedVariableBindsToAFlag would forbid for a
// variable cm exports into a session, and CM_REMOTE is the first that is deliberately both.
func TestRemoteBindsFromTheEnvironment(t *testing.T) {
	if noEnvFlags["remote"] {
		t.Error("--remote is in noEnvFlags, so CM_REMOTE no longer works; " +
			"it is kept out on purpose, and sessionenv.NoInherit is what stops a session keeping it")
	}
}

// A remote attachment does not send this machine's environment to a shell on another one.
//
// What crosses is what describes the terminal; a macOS PATH in front of a Linux shell, or a HOME naming a
// directory that is not there, is the failure this avoids. Explicit --env still arrives, and last, so it
// wins.
func TestApplyRemoteSendsSshdsEnvironmentNotThisOne(t *testing.T) {
	// A whole environment, given rather than taken from this process, so the assertion below is about the
	// policy and not about whatever the developer has exported.
	environ := []string{
		"TERM=xterm-kitty",
		"PATH=/opt/homebrew/bin:/usr/bin",
		"HOME=/Users/someone",
		"KITTY_LISTEN_ON=unix:/tmp/kitty-1",
		"SSH_AUTH_SOCK=/tmp/agent.1",
		"LC_ALL=en_US.UTF-8",
		"AWS_SECRET_ACCESS_KEY=hunter2",
	}

	opts := client.Options{Env: []string{"PATH=/local", "HOME=/local"}}
	applyRemote(&opts, &remoteDialer{target: remote.Target{Host: "work"}}, environ, []string{"FOO=bar"}, "laptop")

	want := []string{"TERM=xterm-kitty", "LC_ALL=en_US.UTF-8", sessionenv.ClientHostVar + "=laptop", "FOO=bar"}
	if !slices.Equal(opts.Env, want) {
		t.Errorf("Env = %q, want %q", opts.Env, want)
	}
}

// The name of the machine watching is both spawned and recorded, and recording it is not optional.
//
// A shell on the far host has no other way to know it is being watched from somewhere else, since a server
// unsets the three SSH_ names from itself and CrossHostVars sends only the terminal and the locale. A prompt
// gated on this is the point: `cm attach --remote ssh://work` otherwise looks exactly like a local session.
//
// Recorded as well, because the variable is in DefaultCapture, so a get-env diff built from a client that
// did not report it would unset what the session was born with. See sessionenv.ClientHostVar.
func TestApplyRemoteNamesTheMachineWatching(t *testing.T) {
	opts := client.Options{ClientEnv: map[string]string{"TERM": "xterm-kitty"}}
	applyRemote(&opts, &remoteDialer{target: remote.Target{Host: "work"}}, []string{"TERM=xterm-kitty"}, nil, "laptop")

	wantEnv := []string{"TERM=xterm-kitty", sessionenv.ClientHostVar + "=laptop"}
	if !slices.Equal(opts.Env, wantEnv) {
		t.Errorf("Env = %q, want %q", opts.Env, wantEnv)
	}
	wantRecorded := map[string]string{"TERM": "xterm-kitty", sessionenv.ClientHostVar: "laptop"}
	if !maps.Equal(opts.ClientEnv, wantRecorded) {
		t.Errorf("ClientEnv = %v, want %v", opts.ClientEnv, wantRecorded)
	}
}

// An unknown hostname sets nothing, rather than exporting a value a prompt would print.
//
// clientHostname returns "" when os.Hostname fails, and presence is what a prompt tests: starship 1.26.0's
// hostname module takes detect_env_vars and checks whether the name is set, not what it holds. A placeholder
// would also be indistinguishable from a machine actually called that.
func TestApplyRemoteWithoutAHostnameSetsNothing(t *testing.T) {
	opts := client.Options{}
	applyRemote(&opts, &remoteDialer{target: remote.Target{Host: "work"}}, []string{"TERM=xterm-kitty"}, nil, "")

	if !slices.Equal(opts.Env, []string{"TERM=xterm-kitty"}) {
		t.Errorf("Env = %q, want just the terminal", opts.Env)
	}
	if opts.ClientEnv != nil {
		t.Errorf("ClientEnv = %v, want nothing recorded", opts.ClientEnv)
	}
}

// And the local-only parts of an attachment are taken off rather than left pointing at this machine.
func TestApplyRemoteReplacesWhatIsLocal(t *testing.T) {
	opts := client.Options{
		SocketPath:    "/tmp/cm-501/server.sock",
		StartServer:   func(context.Context) error { return nil },
		ServerStopped: func() bool { return true },
		// Set from CM_SESSION by a client running inside a local session. It names a session on the local
		// server, so a remote server would resolve it to nothing or to something unrelated.
		InsideSession: "work",
	}
	applyRemote(&opts, &remoteDialer{target: remote.Target{Host: "work"}}, nil, nil, "laptop")

	if opts.Dial == nil {
		t.Error("Dial is nil, so the attachment would still dial a socket on this machine")
	}
	if opts.SocketPath != "" {
		t.Errorf("SocketPath = %q, want it cleared", opts.SocketPath)
	}
	if opts.InsideSession != "" {
		t.Errorf("InsideSession = %q, want it cleared for a remote server", opts.InsideSession)
	}
	if opts.ServerStopped != nil {
		t.Error("ServerStopped is set, so a local `cm server stop` would suppress recovery of a remote server")
	}
	if opts.StartServer == nil {
		t.Error("StartServer is nil, so a client whose remote server died could not ask for it back")
	}
}

// The first dial asks the far end to start a server and later ones do not, which is what "creating one if
// needed" means without letting a reconnect defeat `cm server stop` on the remote.
func TestRemoteDialerStartsOnlyOnTheFirstDial(t *testing.T) {
	d := &remoteDialer{target: remote.Target{Host: "work"}}

	_, first := d.target.ProxyCommand(remote.Dialing{Start: !d.haveDialed})
	d.haveDialed = true
	_, second := d.target.ProxyCommand(remote.Dialing{Start: !d.haveDialed})

	if !slices.Contains(first, "--start") {
		t.Errorf("the first dial runs %q, which does not ask for a server", first)
	}
	if slices.Contains(second, "--start") {
		t.Errorf("a later dial runs %q, which would start a server a stop had just stopped", second)
	}
	// And the recovery path asks explicitly, which is the client's decision rather than the dialer's.
	_, recovery := d.target.ProxyCommand(remote.Dialing{Start: true})
	if !slices.Contains(recovery, "--start") {
		t.Errorf("the recovery command %q does not ask for a server", recovery)
	}
}

// A follower is pointed at the same server, which is the last place a --remote invocation could have
// streamed a local session of the same name.
func TestPointAtServerFollowsTheRemote(t *testing.T) {
	var remoteOpts client.Options
	g := &globals{remote: "ssh://work"}
	if err := g.pointAtServer(&remoteOpts); err != nil {
		t.Fatalf("pointAtServer() error = %v, want nil", err)
	}
	if remoteOpts.Dial == nil || remoteOpts.SocketPath != "" {
		t.Errorf("a remote follower got Dial=%v SocketPath=%q, want a dialer and no path",
			remoteOpts.Dial != nil, remoteOpts.SocketPath)
	}

	var localOpts client.Options
	local := &globals{}
	if err := local.pointAtServer(&localOpts); err != nil {
		t.Fatalf("pointAtServer() error = %v, want nil", err)
	}
	if localOpts.Dial != nil || localOpts.SocketPath == "" {
		t.Errorf("a local follower got Dial=%v SocketPath=%q, want a path and no dialer",
			localOpts.Dial != nil, localOpts.SocketPath)
	}
}

// Completion asks this machine when no remote is named, which is the case that must not regress: the flag
// existing changes nothing about a local shell.
func TestCompletionServerIsLocalWithoutARemote(t *testing.T) {
	g := &globals{configPath: "/nonexistent.toml"}

	ctx, cancel := g.completionDeadline(t.Context())
	defer cancel()
	// No server runs under this test's directories, so a failed dial is expected and is not what is asserted:
	// where it dialed is. An error mentioning ssh would mean a local completion went out over the network.
	_, _, err := g.completionServer(ctx)
	if err != nil && strings.Contains(err.Error(), "ssh") {
		t.Errorf("completionServer() error = %v, which mentions ssh for a local completion", err)
	}
}

// A remote is asked whether or not a connection is already shared, which is slower than a local completion
// and is the point: the names offered are read as the things the command will act on, so this machine's names
// under --remote would be a mistake the user cannot see they are making.
func TestCompletionServerAsksAColdRemote(t *testing.T) {
	// Sharing off, so there is certainly no connection to reuse and this is the cold path.
	path := filepath.Join(t.TempDir(), "cm.toml")
	body := "[remote]\nconnection_persist = \"0\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v, want nil", err)
	}
	g := &globals{remote: "ssh://cm-test-nonexistent.invalid", configPath: path}

	ctx, cancel := g.completionDeadline(t.Context())
	defer cancel()
	_, _, err := g.completionServer(ctx)
	if err == nil {
		t.Fatal("completionServer() error = nil against a host that does not resolve")
	}
	// It reached for the remote rather than falling back to this machine, which the message shows.
	if !strings.Contains(err.Error(), "ssh") {
		t.Errorf("completionServer() error = %v, which does not look like it asked the remote", err)
	}
}

// And it cannot hang on a keystroke. A host that is unreachable rather than slow gives up inside the bound,
// which is why there is a deadline rather than a refusal to ask at all.
func TestCompletionIsBounded(t *testing.T) {
	g := &globals{remote: "ssh://cm-test-nonexistent.invalid", configPath: "/nonexistent.toml"}

	began := time.Now()
	ctx, cancel := g.completionDeadline(t.Context())
	defer cancel()
	if _, _, err := g.completionServer(ctx); err == nil {
		t.Fatal("completionServer() error = nil against a host that does not resolve")
	}
	// Generous over the bound, since an ssh has to be started and reaped, and still far short of what a
	// missing deadline would produce: the handshake alone waits 30s.
	if waited := time.Since(began); waited > completionTimeout+5*time.Second {
		t.Errorf("completionServer() took %v, past the %v bound", waited, completionTimeout)
	}
}

// A malformed remote is an error rather than this machine's names, for the same reason a cold one is asked:
// the names come from where the user pointed, or from nowhere.
func TestCompletionServerRefusesAMalformedRemote(t *testing.T) {
	g := &globals{remote: "http://work", configPath: "/nonexistent.toml"}

	ctx, cancel := g.completionDeadline(t.Context())
	defer cancel()
	_, _, err := g.completionServer(ctx)
	if err == nil {
		t.Fatal("completionServer() error = nil for a malformed remote")
	}
	if !strings.Contains(err.Error(), "ssh://") {
		t.Errorf("error %q does not say what a remote looks like", err)
	}
}

// A completion never starts a server on another machine. Completing a name is a question, and starting a
// server is not part of asking it.
func TestCompletionNeverStartsARemoteServer(t *testing.T) {
	g := &globals{remote: "ssh://work", configPath: "/nonexistent.toml"}

	d, err := g.remoteDialerFor(true)
	if err != nil {
		t.Fatalf("remoteDialerFor() error = %v, want nil", err)
	}
	if !d.noStart {
		t.Fatal("the completion dialer would start a server")
	}
	_, args := d.target.ProxyCommand(remote.Dialing{Start: !d.noStart && !d.haveDialed})
	if slices.Contains(args, "--start") {
		t.Errorf("the completion command %q asks the remote to start a server", args)
	}
}

// A session's directory comes from the machine it will run on.
//
// The regression: attach had this rule and run did not, so `cm run --remote` created its session in this
// machine's working directory, which on the far host is a path that either does not exist or is something
// else. Seen in `cm list` against the remote server, where the CWD column read the local worktree.
//
// All three branches, because the wrong one is silent in each direction: no --dir locally must still follow
// the user, no --dir remotely must defer to the far server, and an explicit --dir must be untouched either
// way rather than being replaced by a local path.
func TestSessionDirComesFromTheMachineThatWillRunIt(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() = %v", err)
	}
	for _, tc := range []struct {
		name   string
		remote string
		dir    string
		want   string
	}{
		{name: "local default", dir: "", want: cwd},
		{name: "local explicit", dir: "/some/path", want: "/some/path"},
		{name: "remote default", remote: "ssh://work", dir: "", want: ""},
		{name: "remote explicit", remote: "ssh://work", dir: "/srv/build", want: "/srv/build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &globals{remote: tc.remote}
			if got := g.sessionDir(tc.dir); got != tc.want {
				t.Errorf("sessionDir(%q) with remote %q = %q, want %q", tc.dir, tc.remote, got, tc.want)
			}
		})
	}
}

// An attachment's connection is keyed on what its agent forwarding depends on, so a master opened before a
// ForwardAgent was added to the ssh config is not reused by an attach made after it. That reuse is what left
// every session on a host without an agent: the master had been up eight hours when the config changed.
func TestRemoteDialerKeysAnAttachmentOnTheSSHConfig(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.1")
	config := func(out string, err error) func(context.Context, string, ...string) ([]byte, error) {
		return func(context.Context, string, ...string) ([]byte, error) { return []byte(out), err }
	}
	base := remote.Dialing{ControlDir: "/tmp/cmtest", ControlPersist: remote.DefaultControlPersist, Start: true}
	yes := "user chancez\nforwardagent yes\n"

	tests := []struct {
		name   string
		dialer remoteDialer
		want   remote.Dialing
	}{
		{
			// A short command needs no agent, so it shares the target's master whatever that forwards.
			name:   "not an attachment",
			dialer: remoteDialer{sshConfig: config(yes, nil)},
			want:   base,
		},
		{
			name:   "forwarding",
			dialer: remoteDialer{forAgent: true, sshConfig: config(yes, nil)},
			want: func() remote.Dialing {
				d := base
				d.ControlKey = yes + "\x00/tmp/agent.1"
				d.ReportAgent = true
				return d
			}(),
		},
		// Sharing off, so the user's own ssh config could otherwise multiplex it through a master of theirs.
		{
			name:   "forwarding without sharing",
			dialer: remoteDialer{forAgent: true, sshConfig: config(yes, nil), persist: -1},
			want: func() remote.Dialing {
				d := base
				d.ControlPersist = -1
				d.Dedicated = true
				d.ReportAgent = true
				return d
			}(),
		},
		// Nothing forwarded, so there is no agent a stale master could be missing.
		{
			name:   "not forwarding",
			dialer: remoteDialer{forAgent: true, sshConfig: config("forwardagent no\n", nil)},
			want:   base,
		},
		// ssh's default, which -G prints anyway, but a missing line must not read as forwarding.
		{
			name:   "no forwardagent line",
			dialer: remoteDialer{forAgent: true, sshConfig: config("user chancez\n", nil)},
			want:   base,
		},
		{
			name:   "config unreadable",
			dialer: remoteDialer{forAgent: true, sshConfig: config("", errors.New("exit status 255"))},
			want: func() remote.Dialing {
				d := base
				d.Dedicated = true
				d.ReportAgent = true
				return d
			}(),
		},
		// A wrapper is not asked for -G, since it may connect instead.
		{
			name:   "not plain ssh",
			dialer: remoteDialer{forAgent: true, command: []string{"kitten", "ssh"}, sshConfig: config(yes, nil)},
			want: func() remote.Dialing {
				d := base
				d.Command = []string{"kitten", "ssh"}
				d.Dedicated = true
				d.ReportAgent = true
				return d
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.dialer.target = remote.Target{Host: "work"}
			tt.dialer.controlDir = "/tmp/cmtest"
			if tt.dialer.persist == 0 {
				tt.dialer.persist = remote.DefaultControlPersist
			}
			got := tt.dialer.dialing(t.Context(), true)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("dialing() = %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// An interactive remote attachment offers the agent its own connection's proxy reported, not this
// machine's SSH_AUTH_SOCK, which names a socket on the wrong machine. A follower drives nothing, so it does
// not ask for one.
func TestApplyRemoteOffersTheForwardedAgent(t *testing.T) {
	d := &remoteDialer{target: remote.Target{Host: "work"}}
	opts := client.Options{SSHAgent: func() string { return "/local/agent" }}
	applyRemote(&opts, d, nil, nil, "laptop")

	d.agent = "/tmp/ssh-X/agent.1"
	if got := opts.SSHAgent(); got != "/tmp/ssh-X/agent.1" {
		t.Errorf("SSHAgent() = %q, want the far end's %q", got, "/tmp/ssh-X/agent.1")
	}
	if !d.forAgent || !opts.RemoteClient {
		t.Errorf("forAgent = %v, RemoteClient = %v, want both true", d.forAgent, opts.RemoteClient)
	}

	follower := &remoteDialer{target: remote.Target{Host: "work"}}
	applyRemote(&client.Options{ReadOnly: true}, follower, nil, nil, "laptop")
	if follower.forAgent {
		t.Error("a read-only attachment asked for an agent connection")
	}
}

// A remote attachment records nothing that names this machine, so `cm get-env` on the far host does not
// hand a shell this machine's sockets. It once gave a Linux shell macOS launchd's agent path.
func TestApplyRemoteRecordsNothingLocal(t *testing.T) {
	opts := client.Options{ClientEnv: map[string]string{
		"TERM":            "xterm-kitty",
		"KITTY_WINDOW_ID": "3",
		"KITTY_LISTEN_ON": "unix:/tmp/kitty-1",
		"SSH_AUTH_SOCK":   "/var/run/com.apple.launchd.x/Listeners",
		"TERMINFO":        "/Applications/kitty.app/Contents/Resources/kitty/terminfo",
	}}
	applyRemote(&opts, &remoteDialer{target: remote.Target{Host: "work"}}, nil, nil, "laptop")

	want := map[string]string{"TERM": "xterm-kitty", "KITTY_WINDOW_ID": "3", sessionenv.ClientHostVar: "laptop"}
	if !maps.Equal(opts.ClientEnv, want) {
		t.Errorf("ClientEnv = %v, want %v", opts.ClientEnv, want)
	}
}

// An attachment forwards each configured socket that is there, to a fresh path on the far end, over a
// connection of its own, and offers those paths once the dial succeeds. A socket that is not there, such
// as fnox forward serve not running, is not forwarded, so the session is born without its variable.
func TestRemoteDialerForwardsTheSocketsThatAreThere(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.1")
	dir, err := os.MkdirTemp("", "cmfwd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	live := filepath.Join(dir, "fnox.sock")
	l, err := net.Listen("unix", live)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })

	n := 0
	yes := "forwardagent yes\n"
	d := remoteDialer{
		target:     remote.Target{Host: "work"},
		controlDir: "/tmp/cmtest",
		persist:    remote.DefaultControlPersist,
		forAgent:   true,
		sshConfig:  func(context.Context, string, ...string) ([]byte, error) { return []byte(yes), nil },
		forwards: []config.SocketForward{
			{Env: "FNOX_FORWARD_SOCK", Socket: live},
			{Env: "GPG_AGENT_SOCK", Socket: filepath.Join(dir, "missing.sock")},
		},
		forwardPath: func() string { n++; return fmt.Sprintf("/tmp/cm-fwd-%d.sock", n) },
	}
	got := d.dialing(t.Context(), true)
	want := remote.Dialing{
		ControlDir:     "/tmp/cmtest",
		ControlPersist: remote.DefaultControlPersist,
		Start:          true,
		Forwards:       []remote.Forward{{Remote: "/tmp/cm-fwd-1.sock", Local: live}},
		ControlKey:     yes + "\x00/tmp/agent.1",
		ReportAgent:    true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dialing() = %+v\nwant %+v", got, want)
	}
	if want := map[string]string{"FNOX_FORWARD_SOCK": "/tmp/cm-fwd-1.sock"}; !maps.Equal(d.pending, want) {
		t.Errorf("pending = %v, want %v", d.pending, want)
	}
	if d.offered != nil {
		t.Errorf("offered = %v before the dial succeeded, want none", d.offered)
	}

	// A follower forwards nothing: it drives nothing, so nothing would follow its sockets.
	d.forAgent = false
	if got := d.dialing(t.Context(), true); got.Forwards != nil || d.pending != nil {
		t.Errorf("a follower's dialing() forwards %+v, pending %v, want none", got.Forwards, d.pending)
	}
}

// An attachment offers the far ends of its own connection's forwards.
func TestApplyRemoteOffersTheForwards(t *testing.T) {
	d := &remoteDialer{target: remote.Target{Host: "work"}}
	opts := client.Options{}
	applyRemote(&opts, d, nil, nil, "laptop")
	d.offered = map[string]string{"FNOX_FORWARD_SOCK": "/tmp/cm-fwd-1.sock"}
	if got, want := opts.Forwards(), d.offered; !maps.Equal(got, want) {
		t.Errorf("Forwards() = %v, want %v", got, want)
	}
}
