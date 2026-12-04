package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/chancez/cm/internal/client"
	"github.com/chancez/cm/internal/config"
	"github.com/chancez/cm/internal/keymap"
	"github.com/chancez/cm/internal/paths"
	"github.com/chancez/cm/internal/remote"
	"github.com/chancez/cm/internal/sessionenv"
	"github.com/chancez/cm/internal/tags"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

func newAttachCommand(g *globals) *cobra.Command {
	var (
		readOnly     bool
		dir          string
		setTitle     bool
		persist      bool
		onRestore    string
		env          []string
		detachKeyArg string
		prefixKeyArg string
		noAttach     bool
		tagArgs      []string
		space        string
		ifRunningArg string
		sizeArg      string
		inShell      bool
		rebind       bool
		switchWindow bool
	)
	cmd := &cobra.Command{
		Use: "attach [session]",
		// The one command typed dozens of times a day, so it gets the shortest name that is not ambiguous.
		Aliases: []string{"a"},
		Short:   "Attach to a session, creating it if needed",
		Long: `Attach to a session, creating it if it does not exist.

Being idempotent is what lets a terminal emulator use one command for both
creating a window's session and reattaching to it after a restart.

With no name, the server allocates one and prints it, which is how a per-window
session is created without the caller inventing names.

--no-attach creates the session and prints its name without attaching, for
pre-creating one that something else will attach to later. Distinct from
'cm run -d', which needs a command and captures its output for a few minutes: this
makes an ordinary shell session with ordinary persistence.
It is created at this terminal's size, or at --size COLSxROWS, or at 24x80 when
there is no terminal; a running session keeps its own size.

A command after -- runs only when this attach creates the session, which includes
starting afresh under the name of an ended session that saved no output. If the
session is already running, the attach fails rather than attaching and silently
not running it; --if-running=attach attaches anyway, without running the command.
Without a command, --if-running has no effect.

An ended session that saved its output comes back as it was, however it ended:
exited, dead after a reboot or crash, or shelved. --no-attach brings it back
without attaching, as 'cm restore' does. A command after -- is ignored, with a
notice on stderr: what on_restore brings back is the session's declared resume
command, else the command its shell was running when it ended, else the program it
was started with. It starts in its recorded directory unless --dir names another.

--in-shell starts your shell as usual and types the command into it once it
prompts, rather than running the command in place of the shell. The shell runs
it as if you had typed it, so its integration reports it to cm list, and quitting
it leaves the session at that shell's prompt rather than ending it.

Detaching leaves the session running. The key is ctrl-\ by default, set by
detach_key in the config file, and overridden for one attachment by --detach-key.

ctrl-] opens an overlay at the bottom of the screen, from which any cm command can
be run without leaving the program in the session: ':' for a command line, 'b' to
bind a name, 's' to switch, 'd' to detach, '?' for the rest. Pressing ctrl-] or
ctrl-\ twice sends it to the program, which is the only way to reach a key cm
intercepts. Set by prefix_key, or --prefix-key for one attachment, and "none"
turns it off.

Attaching from inside another cm session keeps working without an override: the key
leaves the innermost session, and a second press leaves the outer one. The override
matters for another multiplexer, which sees the key first and never passes it on.

--rebind, run inside a session, creates the session as --no-attach does and then
moves this window to it, as 'cm rebind' does, rather than nesting a second client in
it: 'cm attach --rebind white:work' from a shell in a local session makes work on
white, in this session's space, and the window shows it directly. --switch moves
the window as 'cm switch' does, leaving its name where it was. The session moved off
is kept, or ended per rebind_replaces, as 'cm rebind' leaves it.`,
		// Only the args before "--" are the session name; everything after is the command
		// to run, so MaximumNArgs would wrongly reject "attach x -- sh -c ...".
		Args: func(cmd *cobra.Command, args []string) error {
			n := cmd.ArgsLenAtDash()
			if n < 0 {
				n = len(args)
			}
			if n > 1 {
				return fmt.Errorf("expected at most one session name before --, got %d", n)
			}
			return nil
		},
		ValidArgsFunction: completeSessionNames(g),
		RunE: func(cmd *cobra.Command, args []string) error {
			var session string
			if n := cmd.ArgsLenAtDash(); n != 0 && len(args) > 0 {
				session = args[0]
				if err := paths.ValidateSessionRef(session); err != nil {
					return err
				}
			}
			sessionTags, err := tags.ParseAll(tagArgs)
			if err != nil {
				return err
			}
			if err := validateSpaceArg(space); err != nil {
				return err
			}
			ifRunning, ok := ifRunningValues[ifRunningArg]
			if !ok {
				return fmt.Errorf("--if-running %q, want one of %s",
					ifRunningArg, strings.Join(ifRunningNames(), ", "))
			}
			// Refused without --no-attach rather than ignored: an attaching client sizes the session from its
			// own terminal, so a size given here would be dropped without a word.
			if sizeArg != "" && !noAttach {
				return errors.New("--size only applies with --no-attach; an attach takes its terminal's size")
			}
			if err := checkMoveFlags(rebind, switchWindow, noAttach, readOnly, os.Getenv(paths.SessionEnv()), g.remote); err != nil {
				return err
			}
			// Refused for the same reason: with no command there is nothing to type, and accepting it would
			// say a command was going to run when none was.
			command := argsAfterDash(cmd, args)
			if inShell && len(command) == 0 {
				return errors.New("--in-shell needs a command after --")
			}
			size, ok := callerSize(os.Stdout, os.Stderr, os.Stdin)
			if !ok {
				size = conventionalSize
			}
			if sizeArg != "" {
				if size, err = parseSize(sizeArg); err != nil {
					return err
				}
			}
			dirs, err := g.dirs()
			if err != nil {
				return err
			}
			remoteDialer, err := g.remoteDialerFor(false)
			if err != nil {
				return err
			}
			// Where a created session starts: the caller's cwd here, nothing for a remote, whose paths are
			// not this machine's. See globals.sessionDir, which run shares so the two cannot diverge again.
			// Whether it was asked for is recorded first, since a restore honors only a directory that was.
			dirExplicit := dir != ""
			dir = g.sessionDir(dir)
			cfg, err := g.config()
			if err != nil {
				return err
			}

			// The flag wins over the config file, as flags do, and is a single key: the case for changing
			// these on the command line is one attachment rather than every one, such as attaching from
			// inside another multiplexer that claims ctrl-\ for itself.
			detachKeys, err := interceptedKeys(cfg.DetachKeys(), detachKeyArg, client.ParseDetachKey)
			if err != nil {
				return fmt.Errorf("detach key: %w", err)
			}
			prefixKeys, err := interceptedKeys(cfg.PrefixKeys(), prefixKeyArg, client.ParsePrefixKey)
			if err != nil {
				return fmt.Errorf("prefix key: %w", err)
			}
			// Refused rather than resolved by precedence. Every one of these keys is live at once, so a key
			// in both lists means whichever loses is unreachable, and a user who did that by accident would
			// see a working detach and an overlay that never opens. Checked across the lists rather than
			// between two keys, which is the same rule with more than one key to apply it to.
			if err := noSharedKeys(detachKeys, prefixKeys); err != nil {
				return err
			}

			// Parsed here rather than in internal/client so a mistake in the config file is reported by the
			// command that read it, naming the setting, instead of arriving as an unstyled overlay.
			barStyle, err := client.ParseStyle(styleOr(cfg.Overlay.Bar, client.DefaultBarStyle))
			if err != nil {
				return fmt.Errorf("overlay.bar: %w", err)
			}
			bodyStyle, err := client.ParseStyle(styleOr(cfg.Overlay.Body, client.DefaultBodyStyle))
			if err != nil {
				return fmt.Errorf("overlay.body: %w", err)
			}
			selectedStyle, err := client.ParseStyle(styleOr(cfg.Overlay.Selected, client.DefaultSelectedStyle))
			if err != nil {
				return fmt.Errorf("overlay.selected: %w", err)
			}

			overlayKeys, _ := cfg.Keymap(keymap.Overlay)
			// The verbs somebody chose to reach without the prefix. Empty for anybody who bound none, and
			// parsed here so a bad key is reported by the command that read the file. Problems are not fatal
			// for the reason keymap.Problem gives; `cm keys` is what reports them.
			sessionKeys, err := sessionActionKeys(cfg)
			if err != nil {
				return err
			}

			// Taken before anything reads the environment, because Env below forwards this process's
			// whole environment to a session this call creates. See takeResumeFrom.
			resumeFrom := takeResumeFrom(os.Getpid())

			opts := client.Options{
				SocketPath: dirs.ServerSocket(),
				// Recovery for a window whose server died. Every cm command already starts one when none is
				// running, which is why the fix for a frozen window was to open a new one and run any of
				// them; this hands the same machinery to the client that noticed.
				StartServer: func(ctx context.Context) error { return ensureServer(ctx, dirs) },
				// Honored so a stop stays stopped. See paths.ServerStopped.
				ServerStopped: func() bool {
					_, err := os.Stat(dirs.ServerStopped())
					return err == nil
				},
				Session:     session,
				ReadOnly:    readOnly,
				Dir:         dir,
				DirExplicit: dirExplicit,
				Command:     command,
				InShell:     inShell,
				DetachKeys:  detachKeys,
				PrefixKeys:  prefixKeys,
				// What each key means inside the overlay. Problems are not fatal and are not printed here
				// either: a client is what holds someone's terminal, and `cm keys` is the command that
				// reports them. See keymap.Problem.
				Keys:        overlayKeys,
				SessionKeys: sessionKeys,
				// How it is drawn, from [overlay] in the config file.
				BarStyle:      barStyle,
				BodyStyle:     bodyStyle,
				SelectedStyle: selectedStyle,
				// How the overlay runs a cm command. Supplied here rather than built in internal/client,
				// because which binary, which runtime directory, and which commands need a terminal of their
				// own are all this layer's knowledge. See overlayRunner.
				RunCommand: overlayRunner(dirs),
				// And how it hands the terminal to the full picker. Both are supplied here rather than built
				// in internal/client, which would have to guess which binary to run and how to hear back.
				OpenPicker: overlayPicker(g, dirs, pickerBackKey(prefixKeys)),
				// And how it shows the scrollback. See pagerCommand for which command that is.
				OpenPager: overlayPager(cfg.Scrollback.Pager),
				// For `cm doctor`, which compares it with the shell's: a client kitty starts from the Dock
				// has no XDG_CONFIG_HOME and can resolve another file. See checkConfigMismatch.
				ConfigPath: cfg.Path(),
				// Recorded so a shell already running in this session can refresh values that
				// describe the terminal, which may have been replaced since it started.
				ClientEnv: sessionenv.Capture(os.Environ(), cfg.EnvMatcher()),
				// This machine's agent, which is the session's machine unless applyRemote says otherwise.
				SSHAgent:  func() string { return os.Getenv("SSH_AUTH_SOCK") },
				Persist:   persist,
				OnRestore: onRestore,
				Tags:      sessionTags,
				Space:     space,
				// Unconditional, unlike InsideSession below: a script's --no-attach inside a session is no
				// nesting but is still in that session's space.
				SpaceFrom: os.Getenv(paths.SessionEnv()),
				// What the command does when the session is already running. Applied to this attach's
				// first Open only, so a reconnect or an upgrade returns to the session it created.
				IfRunning: ifRunning,
				// Set on the session rather than inherited, because the shim is spawned by the server:
				// whatever this process exported is not in the server's environment and so never
				// reaches the shell. Only applies when this call creates the session.
				//
				// Carries this client's whole environment as well as --env, so a session resembles
				// the thing that created it rather than the shell that happened to start the server,
				// which may be days old. See sessionEnv.
				Env: sessionEnv(env),
				// Tells the server this attach is nested, so the session it is running inside stops
				// reading the bytes passing through it as reports about itself.
				InsideSession: insideCmSession(),
			}
			if remoteDialer != nil {
				if opts.Space == "" {
					opts.Space = callingSpace(cmd.Context(), dirs)
				}
				applyRemote(&opts, remoteDialer, os.Environ(), env, clientHostname())
				if remoteDialer.forwards, err = g.remoteForwards(); err != nil {
					return err
				}
			}
			// Nil unless this process replaced one that was already attached, so an ordinary attach
			// still repaints.
			opts.ResumeFrom = resumeFrom
			logger, closeLog := newClientLogger(dirs, cfg)
			if closeLog != nil {
				defer closeLog.Close()
			}
			opts.Log = logger

			// Said before the attach takes over the terminal, which is the last point stderr is a line of
			// its own. The server is what ignores the command; this only says so, since otherwise the
			// window comes back running something other than what was typed with no word as to why.
			// Not for a replacement client from an upgrade, which re-runs the original argv into a session
			// that is already running.
			if session != "" && len(command) > 0 && resumeFrom == nil {
				noticeIgnoredCommand(cmd.Context(), g, os.Stderr, session)
			}

			if rebind || switchWindow {
				opened, err := openWithoutAttaching(cmd.Context(), dirs, opts, size)
				if err != nil {
					return err
				}
				// The move is this machine's server's, as cm rebind's is, so it goes there with the target
				// qualified by the host it was made on.
				here := *g
				here.remote = ""
				return here.moveWindow(cmd.Context(), moveTarget(g.remote, session, opened), windowMove{
					bind:    rebind,
					replace: rebind && cfg.RebindReplaces,
				})
			}
			if noAttach {
				return createWithoutAttaching(cmd.Context(), dirs, opts, size)
			}

			// Forward the session's title to the outer terminal.
			//
			// A flag rather than a callback that writes the sequence here, which is what this was and
			// where it was a bug: writing to os.Stdout bypassed the terminal internal/client owns, so
			// the title landed inside whatever escape sequence the session was halfway through and the
			// remainder printed as text on screen. The command layer states the policy; the client owns
			// every byte that reaches a terminal. See internal/client.screen.
			opts.SetTitle = setTitle
			// Only here, for an attachment that stays, rather than in applyRemote: a --no-attach or a
			// rebind exits as soon as its Open returns, and would open a master only to let it expire.
			if remoteDialer != nil {
				if err := g.holdShared(remoteDialer, logger); err != nil {
					return err
				}
			}
			// Keyed by pid, which an upgrade's exec keeps, so the replacement takes over the same socket.
			defer serveDiagnostics(cmd.Context(), dirs, cfg, "client-"+strconv.Itoa(os.Getpid()), logger)()
			return runAttach(cmd.Context(), dirs, opts, func(res client.Result) []string {
				if res.MoveTo != "" {
					return moveArgv(cmd, res.MoveTo)
				}
				return upgradeArgv(cmd, args, res)
			})
		},
	}
	f := cmd.Flags()
	f.BoolVar(&readOnly, "read-only", false,
		"follow the session without sending input")
	f.StringVar(&dir, "dir", "", "working directory for a newly created session")
	f.BoolVar(&setTitle, "set-title", true,
		"forward the session's title to the terminal")
	f.BoolVar(&persist, "persist", false,
		"keep this session's content across a reboot")
	f.StringVar(&onRestore, "on-restore", "",
		"what to do when reviving this session: shell, none, prefill, or command (kept with the session)")
	f.StringArrayVar(&env, "env", nil,
		"set a KEY=VALUE in the new session's environment (repeatable, ignored when reattaching)")
	f.StringArrayVar(&tagArgs, "tag", nil,
		"label the new session, as key or key=value (repeatable, ignored when reattaching)")
	f.StringVar(&space, "space", "",
		"put the new session in this space (default: the calling session's, else default; ignored when reattaching)")
	f.StringVar(&detachKeyArg, "detach-key", "",
		`key that detaches this client: "ctrl-<key>" or "none" (default from config)`)
	f.StringVar(&prefixKeyArg, "prefix-key", "",
		`key that opens cm's overlay: "ctrl-<key>" or "none" (default from config)`)
	f.BoolVar(&noAttach, "no-attach", false,
		"create the session and print its name without attaching")
	f.StringVar(&sizeArg, "size", "",
		"with --no-attach, create the session at COLSxROWS rather than this terminal's size")
	f.BoolVar(&inShell, "in-shell", false,
		"type the command into the new session's shell rather than running it in place of the shell")
	f.BoolVar(&rebind, "rebind", false,
		"create the session if needed, then move this window and its name to it, as cm rebind")
	f.BoolVar(&switchWindow, "switch", false,
		"create the session if needed, then move this window to it, as cm switch")
	f.StringVar(&ifRunningArg, "if-running", "error",
		"what a command does if the session is already running: "+strings.Join(ifRunningNames(), " or "))
	// There is deliberately no flag for the resume position. It crosses an upgrade in the environment,
	// because an argv survives the exec as the process's reported command line while a position is true
	// for one instant. See resumeEnvVar.
	//
	// One existed, accepted and ignored, so that a client re-exec'd by a build that still wrote it into
	// the argv did not exit on an unknown flag. Removed once every live client was running a build that
	// writes none: checked by comparing each client's running image against the installed binary, and by
	// ps showing no positions left in any argv.
	_ = cmd.RegisterFlagCompletionFunc("space", completeSpaceNames(g, nil))
	return cmd
}

// checkMoveFlags refuses --rebind and --switch where they cannot do what they say: together, with --no-attach
// or --read-only, which leave no window to move or move none, outside a session, where there is no window this
// runs in, and against a remote given as an address, since the window's name points at a host by its name in
// [remote.hosts]. Refused before anything is created, so a refusal leaves no session behind.
func checkMoveFlags(rebind, switchWindow, noAttach, readOnly bool, callingSession, remoteArg string) error {
	if !rebind && !switchWindow {
		return nil
	}
	flag := "--rebind"
	if !rebind {
		flag = "--switch"
	}
	switch {
	case rebind && switchWindow:
		return errors.New("--rebind and --switch are two ways to move the window; give one")
	case noAttach:
		return fmt.Errorf("%s moves this window, which --no-attach leaves where it is", flag)
	case readOnly:
		return fmt.Errorf("%s moves this window to the session as it is, not as a follower", flag)
	case callingSession == "":
		return fmt.Errorf("%s moves the window this runs in, and this is not in a cm session", flag)
	case remoteArg != "" && remote.ValidateName(remoteArg) != nil:
		return fmt.Errorf("%s needs the host by its name in [remote.hosts], not %s", flag, remoteArg)
	}
	return nil
}

// moveTarget is the session --rebind and --switch move the window to, as cm rebind takes it: what was typed,
// so a name stays a name and is recreated on a restore after it ends, else the ID of the session the server
// named, qualified by the host it is on.
func moveTarget(host, typed string, opened *serverv1.Opened) string {
	ref := typed
	if ref == "" {
		ref = paths.FormatSessionID(opened.SessionId)
	}
	if host != "" {
		return host + ":" + ref
	}
	return ref
}

// ifRunningValues maps --if-running to its wire enum.
//
// error is the default because the alternative is the silent drop this exists to end: `cm attach work --
// make` on a running session attached, exited 0, and never ran make. An enum rather than a bool, so a
// third answer, replacing the running session, is a new value rather than a second flag.
var ifRunningValues = map[string]serverv1.IfRunning{
	"error":  serverv1.IfRunning_IF_RUNNING_ERROR,
	"attach": serverv1.IfRunning_IF_RUNNING_ATTACH,
}

// ifRunningNames lists the accepted --if-running values in a stable order, for help and errors.
func ifRunningNames() []string {
	names := make([]string, 0, len(ifRunningValues))
	for name := range ifRunningValues {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// runAttach attaches a terminal to a session and reports how it ended.
//
// upgradeArgv builds the argv for a replacement process when the server asks this client to upgrade, or
// is nil for a caller that cannot be upgraded. Passed in rather than built here because it depends on
// the parsed command, which belongs to the caller: only it knows which flags were actually set.
func runAttach(
	ctx context.Context, dirs paths.Dirs, opts client.Options,
	upgradeArgv func(client.Result) []string,
) error {
	// Attaching must work whether or not a server happens to be running, which is what
	// lets the user never think about one.
	//
	// Skipped for a remote, where the dialer's first connection carries --start and does this job inside the
	// same ssh. Doing both would pay for two handshakes to reach one server, and the second would be asking
	// a server that is already answering to start.
	if opts.Dial == nil {
		if err := ensureServer(ctx, dirs); err != nil {
			return err
		}
	}

	tty, err := client.OpenTTY(os.Stdin, os.Stdout)
	if err != nil {
		return err
	}

	res, attachErr := client.Attach(ctx, tty, opts)

	// An upgrade replaces this process before the terminal is restored, deliberately.
	//
	// tty.Close writes a full reset and puts the terminal back the way it was found, which is right for
	// a client that is finishing and wrong for one that is about to be replaced: the reset clears the
	// session off the screen, and restoring cooked mode means the replacement has to enter raw mode
	// again. Both are visible, and avoiding them is the whole point of upgrading in place rather than
	// telling someone to close the window. exec keeps the same process, the same descriptors, and the
	// terminal exactly as it is, so the replacement resumes into a screen that never changed.
	//
	// Errors fall through to the ordinary teardown below. A failed exec means this process is still
	// here holding a terminal in raw mode, so it has to restore it and report, rather than leaving a
	// window that looks alive and answers nothing.
	// Moved to a session on another host: replaced by a client attached there, in place, for the reasons an
	// upgrade is. Nothing to resume, since the position belongs to the session being left.
	if res.MoveTo != "" && attachErr == nil && upgradeArgv != nil {
		if err := reexecForMove(upgradeArgv(res)); err != nil {
			_ = tty.Close()
			return fmt.Errorf("moving the client to %s: %w", res.MoveTo, err)
		}
	}

	if res.Upgrade && attachErr == nil && upgradeArgv != nil {
		if err := reexecForUpgrade(upgradeArgv(res), res.ResumeFrom); err != nil {
			// Restored first, for the reason above: the message must be readable and the shell that
			// regains this terminal must not inherit raw mode.
			_ = tty.Close()
			return fmt.Errorf("upgrading the client for %s: %w", res.Session, err)
		}
	}

	// Restore the terminal before printing anything, so the message is not erased by the
	// reset sequence. Close is idempotent, but calling it once keeps the reset from being
	// emitted twice, which would leave a stray character on screen.
	closeErr := tty.Close()

	if attachErr != nil {
		return attachErr
	}
	switch {
	case res.Shelved:
		fmt.Fprintf(os.Stderr, "session %s shelved\n", res.Session)
	case res.Exited && res.ExitCode < 0:
		// A negative code means the shim became unreachable rather than the shell reporting a
		// status, so there is no exit code worth showing.
		fmt.Fprintf(os.Stderr, "session %s ended unexpectedly\n", res.Session)
	case res.Exited:
		fmt.Fprintf(os.Stderr, "session %s ended (exit %d)\n", res.Session, res.ExitCode)
	case res.Detached:
		fmt.Fprintf(os.Stderr, "detached from %s\n", res.Session)
	}
	return closeErr
}

// interceptedKeys resolves the keys a client intercepts, from the config file or from a flag.
//
// One parser for both settings, passed in, because the two differ only in what an empty value means and
// each says so in its own error. A flag replaces the list rather than adding to it: it is for one
// attachment, and a flag that left a configured alternate in place would be a key the user did not ask
// for in a command line they typed to be specific.
func interceptedKeys(
	configured []string, flag string, parse func(string) (client.KeySpec, error),
) ([]client.KeySpec, error) {
	specs := configured
	if flag != "" {
		specs = []string{flag}
	}
	if len(specs) == 0 {
		// Nothing configured, so the parser's own default applies: the detach key falls back to ctrl-\ and
		// the prefix to ctrl-].
		key, err := parse("")
		if err != nil {
			return nil, err
		}
		return []client.KeySpec{key}, nil
	}

	keys := make([]client.KeySpec, 0, len(specs))
	for _, spec := range specs {
		key, err := parse(spec)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// sessionActionKeys resolves the overlay verbs bound to a key in the session.
//
// Refuses a key that is also the detach or prefix key, for the reason noSharedKeys does: every one of these
// is live at once, so a key in two places means whichever loses is silently unreachable.
func sessionActionKeys(cfg *config.Config) ([]client.SessionKey, error) {
	m, _ := cfg.Keymap(keymap.Session)
	var out []client.SessionKey
	for _, def := range m.Actions() {
		switch def.Action {
		case keymap.SessionPrefix, keymap.OverlayDetach:
			// Held in their own fields by the client, since the gate treats each differently.
			continue
		}
		chords := m.Chords(def.Action)
		if len(chords) == 0 {
			continue
		}
		keys := make([]client.KeySpec, 0, len(chords))
		for _, c := range chords {
			key, err := client.ParseKeySpec(c.Name)
			if err != nil {
				// Skipped rather than fatal, and unreachable in practice because Build rejects the same chords
				// with a message naming the setting. Belt and braces in the direction that keeps a terminal:
				// a client is what someone is sitting in front of, and `cm keys` is what reports a bad key.
				continue
			}
			keys = append(keys, key)
		}
		if len(keys) == 0 {
			continue
		}
		out = append(out, client.SessionKey{Action: def.Action, Keys: keys})
	}
	return out, nil
}

// noSharedKeys refuses a key that would be both intercepted keys at once.
func noSharedKeys(detach, prefix []client.KeySpec) error {
	for _, d := range detach {
		if d.Disabled {
			continue
		}
		for _, p := range prefix {
			if !p.Disabled && d.SameKey(p) {
				return fmt.Errorf(
					"%s is both a detach key and the prefix key, so one of them would never fire", d.Name)
			}
		}
	}
	return nil
}
