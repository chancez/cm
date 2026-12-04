package client

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/chancez/cm/internal/capability"
	"github.com/chancez/cm/internal/keymap"
	"github.com/chancez/cm/internal/paths"
	"github.com/chancez/cm/internal/transport"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

const (
	// heartbeatInterval is how often a connected client tells the server it is still there, so a server
	// whose stream to it outlived the client can drop it. See serverv1.Open.heartbeat_ms: the server
	// allows several missed, so this is a quarter of how long a vanished client keeps its attachment.
	heartbeatInterval = 15 * time.Second
	// reconnectInterval is how often to retry while the server is away, for as long as the outage
	// looks like an ordinary restart.
	reconnectInterval = 100 * time.Millisecond
	// reconnectSlowInterval is how often to retry once an outage has outlasted
	// reconnectQuietPeriod.
	//
	// Backing off matters because retrying is now unbounded: a client whose server is never coming
	// back would otherwise dial ten times a second for as long as the window stays open. Reached only
	// after the quiet period, so an ordinary restart still reconnects at the fast interval and pays
	// nothing for this.
	reconnectSlowInterval = 1 * time.Second
	// reconnectQuietPeriod is how long an outage may last before it is worth mentioning.
	//
	// A restart takes about 450ms (docs/architecture.md), so anything under a few seconds is the
	// expected case and logging it is noise: a user restarting the server would get a line per session
	// per restart, which is what made the log useless for finding a real outage. Past this the outage
	// is no longer routine and silence is the worse failure, since the client holds the terminal and a
	// wait looks identical to a hang.
	reconnectQuietPeriod = 3 * time.Second
	// reconnectLogInterval is how often to repeat that an outage is still going.
	//
	// Repeated rather than logged once, so a session that has been waiting ten minutes says so instead
	// of leaving a single stale line from the moment it started waiting.
	reconnectLogInterval = 30 * time.Second
	// inputReadSize bounds a single read of keystrokes. Human input is small; this only
	// needs to cover a paste arriving in one read.
	inputReadSize = 4096
)

// SessionKey is one overlay action reachable from the session without the prefix.
//
// Parsed by the command layer, which is where a configuration mistake is reported by the command that read
// the file, and handed over already resolved: internal/client matches bytes and does not decide what a key
// is called.
type SessionKey struct {
	Action keymap.Action
	Keys   []KeySpec
}

// Open builds the Open message these options describe.
//
// Exists because there is more than one way to create a session -- an interactive attach, and
// `attach --no-attach`, which has no terminal to wire up and so does not go through Attach at all --
// and each used to build its own Open. Nothing made the two agree, so a field added to one was
// silently missing from the other: that is how `--tag` came to work everywhere except
// `--no-attach`, where the tags were accepted, validated, and then dropped on the floor.
//
// The fields left unset are the ones a caller must supply because only it knows them: Rows and Cols
// come from a terminal or a convention, and ResumeFromSeq only means anything to a reconnecting
// client.
func (o Options) Open(session string) *serverv1.Open {
	return &serverv1.Open{
		Session:       session,
		ReadOnly:      o.ReadOnly,
		Command:       o.Command,
		Cwd:           o.Dir,
		CwdExplicit:   o.DirExplicit,
		Env:           o.Env,
		ClientEnv:     o.ClientEnv,
		Persist:       o.Persist,
		OnRestore:     o.OnRestore,
		Tags:          o.Tags,
		Space:         o.Space,
		SpaceFrom:     o.SpaceFrom,
		IfRunning:     o.IfRunning,
		InShell:       o.InShell,
		NoRestore:     o.NoRestore,
		InsideSession: o.InsideSession,
		// Set here rather than by each caller, which is the whole point of this constructor: a field
		// added to one Open and missed on another is how --tag came to work everywhere except
		// --no-attach. Every client describes itself the same way as a result.
		ClientVersion: paths.Version(),
		ClientPid:     int32(os.Getpid()),
		ClientConfig:  o.ConfigPath,
		// Beside the version because only this process knows either. Attach is the one hop a client's
		// capabilities could not reach before: they were sent on `cm doctor` and `cm version` alone, so a
		// server learned nothing about a client that only ever attached.
		ClientCapabilities: capability.Client().Strings(),
		// What the terminal can draw, as distinct from what this build can do. Unset by every caller and
		// filled by Attach, so `attach --no-attach` and any other Open with no terminal behind it reports
		// false, which is correct: there is nothing there to draw an image.
		TerminalKittyGraphics: o.terminalGraphics,
		// Questions handed to this client that it has not answered, so a reconnect does not lose them. Empty
		// on a first attach, and empty from a caller that never received one. See pendingQueries.
		OutstandingQueries: o.outstandingQueries(),
		SshAgent:           o.sshAgent(),
		Forwards:           o.forwards(),
		RemoteClient:       o.RemoteClient,
		Notice:             o.openNotice,
	}
}

// sshAgent is the agent this client offers, asked now because a reconnect may have a new one.
func (o Options) sshAgent() string {
	if o.SSHAgent == nil {
		return ""
	}
	return o.SSHAgent()
}

// forwards are the sockets this client forwards, asked now for the same reason as sshAgent.
func (o Options) forwards() map[string]string {
	if o.Forwards == nil {
		return nil
	}
	return o.Forwards()
}

// Options configures an attachment.
type Options struct {
	// SocketPath is the server's socket. Ignored when Dial is set.
	SocketPath string
	// Dial opens a connection to the server, for a server that is not reachable through a socket path on
	// this machine.
	//
	// Nil dials SocketPath, which is every local caller, so this changes nothing for them. Set by a client
	// with --remote, where the connection is a program: see internal/transport.DialServerVia.
	//
	// A hook rather than a transport this package selects, because choosing one means knowing about ssh,
	// remote references and where a cm binary lives on another machine, none of which is this package's
	// business. What it needs is a connection, and a function is the smallest way to say so.
	//
	// Called once per attempt of the reconnect loop, including every retry during an outage, which is what
	// makes a dropped link behave exactly like a server restart: the same loop, the same notice, the same
	// resume from lastSeq.
	Dial func(context.Context) (transport.Conn, serverv1.ServerClient, error)
	// Session to attach to. Empty asks the server to allocate a name.
	Session string
	// ReadOnly follows the session without sending input.
	ReadOnly bool
	// Command overrides the shell when creating.
	Command []string
	// Dir is the working directory when creating.
	Dir string
	// DirExplicit says Dir was asked for rather than filled in from this process's working directory. A
	// revive of an ended session honors only an explicit one. See Open.cwd_explicit.
	DirExplicit bool
	// Env holds extra KEY=VALUE entries when creating.
	Env []string
	// ClientEnv holds terminal-related variables from this client's environment, recorded by the
	// server so a shell inside the session can refresh them later.
	ClientEnv map[string]string
	// Persist requests that this session's content survive a reboot.
	Persist bool
	// OnRestore overrides the configured restore behavior for this session.
	OnRestore string
	// IfRunning is what Command does when the session is already running: refused, or dropped with an
	// attach. The zero value attaches, which is what every caller but `cm attach` wants. Applies to the
	// first Open only; see runSession.
	IfRunning serverv1.IfRunning
	// InShell types Command into the user's shell once it prompts, rather than running it in place of the
	// shell, so the session's shell outlives it.
	InShell bool
	// Tags label a session being created, for grouping and filtering. Ignored when attaching to a
	// session that already exists, since an attach is not how tags are changed.
	Tags map[string]string
	// Space is the space a session being created is put in. Empty lets the server decide: the space of the
	// session this client is inside, else default. Ignored when attaching to one that exists.
	Space string
	// SpaceFrom is the session whose space a created session takes when Space is empty: the one this client
	// runs inside. See Open.space_from.
	SpaceFrom string
	// DetachKeys are the keys that detach, the first of which is the one named in help. An empty list
	// means the default key rather than none, since an unset setting must not remove the only way to
	// leave a session.
	DetachKeys []KeySpec
	// PrefixKeys are the keys that open the overlay, the first of which is named in help. An empty list
	// intercepts nothing, so a caller that does not want an overlay gets none: see KeySpec.live.
	//
	// A list rather than one key for the reason keySet gives: two ways to reach the same thing is an
	// ordinary want, and the alternative is a second setting for a second key.
	PrefixKeys []KeySpec
	// Keys is what each key means inside the overlay, from the config file. The zero value means the
	// built-in defaults, which is what every caller that has no config to read wants.
	Keys keymap.Map
	// SessionKeys are the overlay verbs bound to a key in the session itself, so they are reached without
	// the prefix. Empty for every caller that did not ask for one, which is the default: each is a key
	// taken from every program in the session.
	//
	// detach and prefix are session actions too and stay in their own fields, because the gate treats them
	// differently: one is what the handover escape counts and the other hands the rest of a read to the
	// overlay.
	SessionKeys []SessionKey

	// BarStyle, BodyStyle and SelectedStyle are how the overlay's three regions are drawn. Empty means the
	// default. See ParseStyle for why these are configurable at all.
	BarStyle      Style
	BodyStyle     Style
	SelectedStyle Style

	// RunCommand runs a cm command the overlay was asked to run, and returns what it printed.
	//
	// Supplied by the caller rather than done here, because how to invoke cm is the command layer's
	// business: which binary, which runtime directory, and which commands are refused because they want a
	// terminal of their own. This package would have to guess all three. sessionRef is the session the
	// command should act on, spelled as a reference.
	//
	// Nil disables running commands, which is what every caller that is not `cm attach` does. The keys
	// still work; a command reports that it cannot run rather than appearing to do nothing.
	RunCommand func(ctx context.Context, sessionRef string, args []string) (string, error)
	// OpenPicker hands the terminal to cm's session picker and reports the session the user chose, empty
	// when they chose none.
	//
	// Supplied by the caller for the same reason RunCommand is: this package would have to guess which
	// binary to run and how to hear the answer back from it. Nil disables the overlay's picker binding.
	//
	// Called with nothing in this process reading the terminal, which is what terminalInput.suspend
	// guarantees: two readers on one terminal means the keystroke goes to whichever the kernel wakes
	// second.
	OpenPicker func(ctx context.Context) (chosen string, err error)
	// OpenPager hands the terminal to the user's pager to show content, the session's scrollback, and
	// returns when the pager exits.
	//
	// Supplied by the caller because which pager to run is configuration, and this package reads none. Nil
	// disables the overlay's pager binding. Called with nothing in this process reading the terminal and
	// with the terminal in the mode it had before the attachment, which is what a pager started from a
	// shell expects.
	OpenPager func(ctx context.Context, content []byte) error
	// NoRestore skips the screen repaint that normally opens an attachment, streaming only what arrives from
	// now on.
	//
	// For a follower that is not painting a terminal, where the repaint duplicates output the caller has
	// already printed.
	NoRestore bool

	// InsideSession names the cm session this client is itself running in, when it is running in one.
	//
	// Tells the server that this attachment is nested, so the parent session stops attributing the
	// bytes passing through it to itself. See Session.beginHosting for why the server cannot work
	// that out alone.
	//
	// Set by the caller rather than read here, so the one place that consults the environment is the
	// command layer and this package stays a library. InsideCmSession is the helper that decides it.
	InsideSession string

	// ConfigPath is the config file this client resolved, reported to the server so `cm doctor` can name a
	// client that reads a different one from the shell running it. Empty reports nothing.
	ConfigPath string

	// SSHAgent reports the ssh agent this client offers the session, as a socket path on the server's
	// machine, or empty for none. Nil offers none.
	//
	// A function because the answer can change between Opens: a remote client's agent is the socket sshd
	// made for the current connection, so every reconnect has a new one, and it is known only once the dial
	// has completed. See serverv1.Open.ssh_agent.
	SSHAgent func() string
	// Forwards reports the other sockets this client forwards the session, by variable, as paths on the
	// server's machine. Nil offers none. A function for SSHAgent's reason. See serverv1.Open.forwards.
	Forwards func() map[string]string
	// RemoteClient says this client is on another machine than the server. See serverv1.Open.remote_client.
	RemoteClient bool

	// Output, when set, receives the session's bytes instead of the terminal.
	//
	// For a caller that is not painting a terminal and wants to transform what it writes -- stripping escape
	// sequences, say. The terminal is still opened, since the attachment needs its size and stdin, but nothing
	// is written to it.
	//
	// A hook rather than letting the caller pass its own writer to OpenTTY, because a TTY needs an *os.File
	// for the ioctls that report size and set raw mode, and a filter is not a file.
	Output io.Writer

	// Log records what the client did, for diagnosing an attachment that misbehaved.
	//
	// Both Attach and runSession install a discarding logger when one is not supplied, so no call site needs a
	// nil check. Defaulted in both rather than only in Attach because runSession is driven directly by its
	// tests, where a nil logger was a panic in whichever branch happened to log rather than a missing line.
	//
	// A client has diagnostics nothing else can see -- how often it reconnected, where it resumed from, input
	// it had to hold across an outage -- and until this existed they were invisible.
	Log *slog.Logger

	// OnAttached, when set, is called once the server has opened the session on this connection.
	//
	// A reliable readiness signal, which OnMetadata is not: metadata is delivered when the session reports a
	// title or directory, so a quiet session never fires it. Anything that has to order an action after the
	// attachment is live -- sending input, say -- needs this instead. Called on every connection, so a
	// reconnect signals again.
	OnAttached func()

	// SetTitle forwards the session's title to the terminal, as OSC 2.
	//
	// Here rather than in a caller's OnMetadata, which is what this replaced and where it was a bug: the
	// title was written straight to os.Stdout, outside TTY and outside any ordering with the session's
	// output, and it landed in the middle of the program's escape sequences. Only this package knows when
	// the terminal can safely be written to, so only this package writes to it. See screen.
	SetTitle bool

	// OnMetadata, when set, is called as the session reports its title and directory.
	//
	// This is how a terminal emulator learns values the shell reported to cm rather than to the
	// terminal, so it can retitle a tab or open a new window in the right place.
	OnMetadata func(SessionMetadata)

	// ResumeFrom, when set, starts this attachment as a resume rather than a fresh one.
	//
	// For a client replacing one that was asked to upgrade: the terminal already shows the session, so it
	// wants the bytes it missed rather than a repaint. Without it an upgrade would clear and redraw the
	// screen, which is exactly the visible seam the feature exists to avoid, and would also lose the
	// scrollback the terminal holds above the current screen.
	//
	// Distinct from the reconnect position the loop maintains internally, which describes an outage this
	// process lived through. This one is inherited across an exec, so it cannot be discovered locally.
	ResumeFrom *uint64

	// OnOutput, when set, is called after each chunk of output is written, with the position one past its
	// last byte.
	//
	// Exists so a follower can tell when it has caught up to a position it learned elsewhere. `cm send
	// --follow` knows from the wait's reply how far the server had consumed, but not how much of that has
	// reached it; without this it stopped following as soon as the wait returned and truncated whatever was
	// still in flight, losing the command's output about a third of the time.
	OnOutput func(next uint64)

	// StartServer, when set, starts a server and waits for it to accept connections.
	//
	// Supplied by the caller rather than done here, because spawning a process is not this package's
	// business. Its absence disables recovery, which is what a caller that has no business starting one
	// gets.
	//
	// Why a client starts one at all: a server that dies leaves every attached window frozen over a live
	// shell, and nothing in the system notices. The recovery was to open a new window and run any cm
	// command, since every one of them starts a server, so the machinery already existed and only the
	// client could not reach it.
	StartServer func(context.Context) error

	// ServerStopped reports whether the server was stopped on purpose. Nil means never.
	//
	// Consulted before starting one, because a stop has to stay stopped: restoring a database snapshot and
	// running a server in the foreground both need nothing starting one behind your back. Honored for
	// stoppedGrace rather than forever, so an upgrade that died between stopping and starting does not
	// leave every window waiting for a server nobody will start.
	ServerStopped func() bool

	// notice overrides the on-screen outage indicator, and is unexported because only a test sets it: a
	// terminal cannot be faked from outside this package, since whether output is one is read from the
	// file descriptor. Nil means Attach builds the real one from the terminal it was given.
	notice *outageNotice

	// screen is the single writer to the terminal, carried here so it survives a reconnect.
	//
	// On Options rather than a parameter for the reason notice is: it is nobody's business outside this
	// package, and threading a twelfth argument through runSession would touch every test that drives it.
	// It has to outlive one connection because the tracker inside it describes the terminal, which does
	// not reset when a stream does. Nil means one is built on the spot, which is what a test calling
	// runSession directly gets.
	screen *screen

	// terminalGraphics records what this client's terminal answered when asked whether it can draw kitty
	// graphics, so Open can report it. Set by Attach after probing rather than by a caller: only the
	// process holding the terminal can establish it. See probeGraphics.
	terminalGraphics bool

	// pending remembers questions the server handed this client, so a reconnect can re-offer them and the
	// reply that comes back can still be matched.
	//
	// On Options and outliving one connection for the same reasons screen is, and here the second reason is
	// the whole point: a memory rebuilt per stream would forget exactly what it exists to carry. Nil means one
	// is built on the spot, which is what a test calling runSession directly gets.
	pending *pendingQueries

	// instance names this attachment's client to the server, the same on every connection it makes, so a
	// reconnect lets the server drop whatever earlier stream it is still holding for it. See
	// serverv1.Open.client_instance. Per Attach rather than per process, since two Attach calls are two
	// clients; empty for a test calling runSession directly, which then drops nothing.
	instance string

	// heartbeat replaces heartbeatInterval, for a test. Zero means heartbeatInterval.
	heartbeat time.Duration

	// openNotice is a line for a session this client's next Open creates to say, set by Attach while it starts
	// one in place of a session its server lost. See serverv1.Open.notice.
	openNotice string
}

// outstandingQueries returns questions to re-offer, consuming them.
//
// A method on Options so Open stays the one place that describes this client, which is what keeps a field from
// being added to one Open and missed on another.
func (o Options) outstandingQueries() [][]byte {
	if o.pending == nil {
		return nil
	}
	return o.pending.take()
}

// SessionMetadata is what a session reports about itself.
type SessionMetadata struct {
	Title string
	// Cwd is the decoded working directory, empty if the shell has not reported one.
	Cwd string
	// CwdIsLocal is false once a session has ssh'd elsewhere, in which case acting on Cwd
	// locally is wrong.
	CwdIsLocal bool
}

// movesAcross reports whether a switch is to a session on another host, and if so turns it into a MoveTo for
// the caller, since this process's connection reaches one server. A qualified reference is the only kind
// with a ':' in it; every one this server can answer is a name or an ID.
func movesAcross(result *Result) bool {
	if !strings.Contains(result.SwitchTo, ":") {
		return false
	}
	result.MoveTo, result.SwitchTo = result.SwitchTo, ""
	result.Detached, result.Upgrade = false, false
	return true
}

// Result describes how an attachment ended.
type Result struct {
	// Session is what to call the session when talking to the user: the name it was attached by, or its
	// ID with the sigil when it has no name. What "detached from ..." prints.
	Session string
	// SessionID is the session's identity, and what any later call about this session should use.
	//
	// Distinct from Session because a name is a binding: it can be pointed at a different session while
	// this client is attached, so reconnecting by name could land somewhere else. Reconnecting by ID
	// either finds the same session or fails, and failing is the right outcome for a client whose
	// session is gone.
	SessionID string
	// Detached is true when the user detached rather than the session ending.
	Detached bool
	// SwitchTo is the session reference the server asked this client to show instead, or empty.
	//
	// Always empty by the time Attach returns: a switch is handled inside the reconnect loop, so a caller
	// never sees one in progress. It lives here because the loop needs it out of runSession, which reads
	// the server's event, and because a test can then assert what was asked for.
	SwitchTo string
	// MoveTo is a session on another host the server asked this client to show instead, as host:@id.
	//
	// Not handled in the reconnect loop as a switch is, because this process's connection is to one server
	// and the session is on another. Acted on by the caller, which replaces the process with one attached
	// there, for the reason Upgrade is: that needs the argv and the terminal.
	MoveTo string
	// Upgrade is true when the server asked this client to come back on a newer build rather than
	// exit. Detached is also set, since an upgrade is a detach that returns.
	//
	// Acted on by the caller rather than here, because replacing the process needs the argv this one
	// was started with and the terminal it owns, neither of which belongs to this package.
	Upgrade bool
	// ResumeFrom is how far output had been consumed when the attachment ended, so a replacement
	// process can pick up exactly there instead of repainting.
	//
	// Only meaningful with Upgrade. Nil when the client never got far enough to have a position, in
	// which case a replacement does an ordinary fresh attach.
	ResumeFrom *uint64
	// Exited is true when the session's shell exited.
	Exited   bool
	ExitCode int
	// Shelved is true when the session ended because `cm shelve` ended it. Exited is set too. A client on a
	// terminal does not return with it, since it offers a restore instead: see shelvedNotice.
	Shelved bool

	// storeInstance is the database that issued SessionID, as Opened reported it. Empty from a server
	// predating it. See sessionReplaced.
	storeInstance string
}

// readsTerminal reports whether anything in this attachment will consume a keystroke.
//
// Three things can, and a client that does none of them has no use for a terminal reader: input
// forwarding, the detach key, and the overlay's prefix key. A follower is the case that matters --
// ReadOnly, both keys off, output going to a pipe -- and `cm read --follow` said as much long before this
// existed, in the comment above its OpenTTYCooked call: "A follower sends no input, so raw mode would buy
// nothing".
//
// Stated over what a reader is *for*, rather than as a list of commands that do not want one. Keying off
// ReadOnly alone was the obvious alternative and is wrong in a way that costs a key rather than an error:
// `cm attach --read-only` is interactive and still reserves both keys, so it would have been left with no
// way out but killing the process.
func (o Options) readsTerminal(tty *TTY) bool {
	if !o.ReadOnly {
		// Keystrokes reach the session.
		return true
	}
	if !keySet(o.DetachKeys).allDisabled() {
		// An empty DetachKeys means the default key rather than none, so this holds for any caller that did
		// not deliberately turn it off. See where Attach defaults it.
		return true
	}
	return keySet(o.PrefixKeys).live() && o.overlayEnabled(tty)
}

// overlayEnabled reports whether the overlay has a terminal of its own to paint on.
//
// The overlay needs one, so anything else -- a follower streaming to a pipe, a caller filtering the
// output -- gets no prefix key at all rather than one that swallows a keystroke and shows nothing for it.
// The same condition the screen uses to decide whether it paints.
func (o Options) overlayEnabled(tty *TTY) bool {
	return o.Output == nil && tty.IsTerminal() && !o.NoRestore
}

// Attach connects a terminal to a session and runs until detach or session end.
//
// The terminal is put into raw mode once and restored once, around the whole attachment
// including reconnects. That is deliberate: a server restart should look like the session
// briefly freezing, not like the client exiting and starting again.
func Attach(ctx context.Context, tty *TTY, opts Options) (Result, error) {
	var result Result
	result.Session = opts.Session

	// Defaulted here rather than at each use, so nothing has to nil-check a logger.
	if opts.Log == nil {
		opts.Log = slog.New(discardLogHandler{})
	}
	log := opts.Log.With("session", opts.Session)

	// resumeFrom tracks how far output has been consumed, so a reconnect asks for exactly
	// what was missed instead of a fresh repaint.
	//
	// Seeded from the options when this process is replacing one that was asked to upgrade. Its terminal
	// still shows the session, so the first attach is a resume rather than a repaint, which is what makes
	// an upgrade look like a freeze instead of a redraw.
	resumeFrom := opts.ResumeFrom

	// Keystrokes typed while the server is away are held here and flushed on reconnect, so
	// a freeze does not silently swallow input.
	var pending []byte

	// SIGWINCH is the only way a client learns its terminal was resized.
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)

	// Reading the terminal must not block the reconnect loop, so input is read on its own goroutine and
	// delivered over a channel. One reader for the whole attachment, reconnects included, because the
	// terminal does not change when a connection does.
	//
	// Cancellable, which is what lets the overlay hand the terminal to `cm tui` and take it back: see
	// terminalInput.
	//
	// Built only when something will consume a keystroke, which readsTerminal decides. A follower
	// streaming to a pipe forwards no input and reserves no key, so a reader there has nothing to deliver
	// to, and on Linux it does worse than nothing: cancelreader registers the descriptor with epoll,
	// which accepts a pipe or a tty and refuses a regular file or /dev/null. `cm read --follow` and
	// `cm send --follow` therefore exited 1 with "preparing to read the terminal: add reader to epoll
	// interest list" whenever stdin was redirected, which is every script, cron job and CI run. Not
	// reproducible on darwin, whose cancelreader is select-based and accepts all of them.
	in := newIdleInput()
	if opts.readsTerminal(tty) {
		reader, err := newTerminalInput(tty)
		switch {
		case err == nil:
			in = reader
		case tty.InputIsTerminal():
			// A terminal cm cannot read is not usable: every keystroke would be dropped and the key that
			// ends the attachment could not be pressed. Failing says so, where degrading would leave a
			// window that looks attached and answers nothing.
			return result, err
		default:
			// Not a terminal, so there was no keystroke to lose and this is a fact rather than a failure.
			// The case that made it one: `cm attach --read-only session < /dev/null > log &` is a
			// reasonable thing to run, and on Linux cancelreader registers the descriptor with epoll,
			// which refuses /dev/null and a regular file. It exited 1 without attaching, and two e2e
			// tests that background a read-only client that way had been failing on it.
			//
			// Attempted rather than skipped up front, because stdin not being a terminal does not mean
			// nothing can send: a pipe is readable and epoll takes it, so ctrl-\ written into one still
			// detaches. Only the failure is tolerated, and only here.
			log.Debug("attached without reading the terminal", "error", err)
		}
	}
	// Suspended either way. With no reader there is nothing to stop, and saying so once here is cheaper
	// than a second condition on the way out.
	defer in.suspend()

	// outage tracks the current disconnection: when it started, whether it has been reported, and
	// whether this client has ever been connected at all.
	//
	// Retrying is deliberately unbounded, and replaces a 30s budget that killed real sessions. That
	// budget was set on a client's *first* failure and never reset on a successful reconnect, so it was
	// a limit on a client's whole lifetime rather than on one outage: a window open for hours had
	// already spent it on earlier restarts, and the next restart closed it. Observed with three
	// sessions dying together while every other session reconnected, the difference being only that
	// those three had first reconnected hours earlier.
	//
	// Unbounded is also the right behavior independent of that bug. The shim holds the pty and the shell
	// keeps running, so a server that is slow to come back is a reason to wait, not a reason to discard
	// a terminal someone is using. The cancel signal is ctx, which a closing window delivers, so
	// nothing waits forever against the user's wishes.
	// ref is what each attempt asks for. It starts as whatever the caller gave, so the first Open is the
	// request the user made, and becomes an ID or a switch target as the loop learns better.
	ref := opts.Session
	// named is the last name this window asked for, empty while it was asked for by ID. What a session lost
	// with its server's database is started again by, since a window restored from its saved state would
	// ask for the same name. Not the name Opened reports, which describes the session rather than the
	// request and can be an ID.
	named := sessionName(ref)
	// lost is the session this window was on when its server turned out to have no record of it, kept while a
	// session is being started in its place, so a refusal to start one can say what was lost. Nil otherwise.
	var lost *SessionGoneError
	// lastRef is the session this window was on before ref, which is what the overlay's l goes back to.
	//
	// Here rather than in the overlay because the overlay is rebuilt per connection and this outlives one,
	// and it is per window rather than per session: two clients attached to the same session arrived from
	// different places. Empty until the first switch, which is what makes l say so on a fresh window.
	lastRef := ""

	// Painted only by a client that owns a terminal and is willing to have it repainted. NoRestore marks
	// the followers, which stream bytes to a pipe where an escape sequence is corruption rather than
	// information, and it is the same signal the gap repaint keys on.
	// One writer for everything this attachment puts on the terminal, built here so it outlives a
	// reconnect: the tracker inside it describes the terminal, and the terminal does not reset when a
	// stream does.
	if opts.screen == nil {
		opts.screen = newScreen(screenDest(tty, opts), opts.Output == nil && tty.IsTerminal(), opts.Log)
	}
	// Built here for the same reason the screen is: it has to outlive a reconnect. Its whole purpose is to
	// carry questions across one, so a memory created per stream would forget exactly what it exists to keep.
	if opts.pending == nil {
		opts.pending = &pendingQueries{}
	}
	opts.instance = rand.Text()

	notice := opts.notice
	if notice == nil {
		notice = &outageNotice{
			// Through the screen rather than straight at the terminal, so a notice cannot land inside a
			// half-written sequence. It builds its line with one Fprintf, so this is one injection.
			out:      injectWriter{opts.screen},
			size:     tty.Size,
			enabled:  tty.IsTerminal() && !opts.NoRestore,
			quietFor: reconnectQuietPeriod,
		}
	}

	// Ask the terminal whether it can draw images, and do not wait for the answer.
	//
	// Not waiting is the design rather than a shortcut. The answer decides whether the server sends images,
	// but it does not have to decide that at Open: a yes arriving later is reported then, and the server sends
	// the images at that point. Waiting instead put a bound on the attach path, and any bound is too small for
	// some link. See graphicsProbe.
	//
	// Skipped for a resume, for two reasons pointing the same way. A resuming client is not repainted, so it
	// is sent no images and needs no answer; and a terminal that cannot parse an APC prints the question
	// itself, which is harmless only because a fresh attach's repaint opens by clearing the screen. Skipped
	// with no terminal too, which is a follower writing to a pipe: nothing there draws an image, and the
	// question would be corruption in the file.
	var gfxProbe graphicsProbe

	// Tell whatever owns this client's stdout that a client is attached here, when this client could not
	// tell a server instead. Nil when there is nothing to say or nowhere to say it; see newNestingAnnouncer.
	//
	// Withdrawn on the way out rather than at the end of each connection, because the fact is about this
	// process holding the terminal, which a reconnect does not interrupt. Deferred before the loop so every
	// way of leaving it withdraws, including an upgrade: the replacement process announces itself with a
	// nonce of its own, and the parent would otherwise keep this one forever.
	nesting := newNestingAnnouncer(opts, tty, opts.screen)
	defer nesting.withdraw()

	starter := &serverStarter{start: opts.StartServer, stopped: opts.ServerStopped}

	var outage outageState
	// Reads the terminal while the loop has no connection, so the detach key still works. See outageInput.
	outageKeys := &outageInput{in: in, detach: opts.detachKeySet()}
	// leaveOutage ends an attachment detached during an outage. The notice goes with it, so the shell does
	// not inherit a row of inverse video.
	leaveOutage := func() (Result, error) {
		notice.clear()
		log.Info("detached while waiting for the server", "waited", outage.waited().Round(100*time.Millisecond))
		result.Detached = true
		return result, nil
	}
	// waitOutage sleeps before the next attempt, reporting a detach or a cancellation.
	waitOutage := func() (detached bool, err error) {
		detached = outageKeys.during(ctx, func(ctx context.Context) { err = outage.sleep(ctx) })
		return detached, err
	}
	// startAgain points the next attempt at a session named name, in place of the one this window lost.
	startAgain := func(name string, gone *SessionGoneError) {
		ref, named, lost = name, name, gone
		// A fresh shell: no position to resume from, and nothing typed for the old one.
		resumeFrom = nil
		pending = pending[:0]
	}
	// askGone shows the notice for a lost session and reports the name to start in its place, empty for a
	// detach. reason is why the last attempt to start one failed, empty before any.
	askGone := func(gone *SessionGoneError, reason string) (string, error) {
		// What New session starts: the name this window last asked for, or, for a window attached by ID, the
		// name the session went by. An ID is never created, so asking for the old one again finds nothing,
		// and a window attached by ID is usually one cm re-exec'd that way, by a switch or an upgrade, after
		// it was opened by name. A session that never had a name offers nothing to start: a session with no
		// name is one nothing can come back to by asking again.
		startAs := cmp.Or(named, sessionName(gone.Session))
		if opts.ReadOnly {
			// A follower does not start a shell it was only watching.
			startAs = ""
		}
		n := &shelvedNotice{
			session:       gone.Session,
			readOnly:      opts.ReadOnly,
			gone:          true,
			startAs:       startAs,
			reason:        reason,
			keepScreen:    true,
			barStyle:      styleOr(opts.BarStyle, DefaultBarStyle),
			bodyStyle:     styleOr(opts.BodyStyle, DefaultBodyStyle),
			selectedStyle: styleOr(opts.SelectedStyle, DefaultSelectedStyle),
		}
		choice, err := waitShelved(ctx, tty, &opts, n, gone.ID, in, winch, opts.detachKeySet())
		switch {
		case err != nil:
			return "", err
		case choice == shelvedStart:
			log.Info("starting a session in place of the lost one", "name", startAs, "old_session_id", gone.ID)
			return startAs, nil
		}
		// Detached, which leaves as the window did before it had a notice: with the error saying what was lost.
		return "", gone
	}
	for {
		var (
			conn transport.Conn
			cl   serverv1.ServerClient
			err  error
		)
		// The connection lives on ctx, the attachment's, while dctx can only abandon the dial in progress. A
		// remote connection is an ssh whose life its context bounds, and the dial that ends an outage runs
		// under outageInput.during, which cancels its context on the way out: dialled with that, every
		// connection made after an outage was killed the moment it was made, and two clients that had waited
		// out a laptop's sleep re-attached every two seconds from then on.
		var endConn context.CancelFunc
		dial := func(dctx context.Context) {
			life, abandon := context.WithCancel(ctx)
			stop := context.AfterFunc(dctx, abandon)
			conn, cl, err = opts.connect(life)
			if !stop() && err == nil {
				// Abandoned as it completed. Closed rather than handed on with its context already cancelled.
				conn.Close()
				conn, cl, err = nil, nil, dctx.Err()
			}
			if err != nil {
				abandon()
				return
			}
			endConn = abandon
		}
		if outage.waited() > 0 {
			// Read during the dial too, which is what a dead remote needs: one attempt can take as long as
			// ssh takes to give up connecting, and a detach key read only between attempts would wait that long.
			if outageKeys.during(ctx, dial) {
				if err == nil {
					conn.Close()
				}
				return leaveOutage()
			}
		} else {
			dial(ctx)
		}
		if err != nil {
			// A first attempt that cannot reach the server is a hard failure: there is no session on
			// screen to preserve and no reason to think one is coming. Once connected, the same error
			// means an outage, which is waited out however long it takes.
			if !outage.everConnected {
				return result, fmt.Errorf("connecting to server: %w", err)
			}
			outage.begin(err, resumeFromValue(resumeFrom), len(pending))
			outage.report(log)
			notice.update(outage.waited(), starter.attempt(ctx, outage.waited(), time.Now()))
			if detached, waitErr := waitOutage(); detached {
				return leaveOutage()
			} else if waitErr != nil {
				return result, waitErr
			}
			continue
		}
		log.Debug("connected to the server", "resume_from", resumeFromValue(resumeFrom))
		// Reached the server, so any outage is over. Logged only if it was reported, which keeps an
		// ordinary restart silent on both sides rather than announcing a recovery nobody was told about.
		outage.end(log)
		// What was typed during the outage goes to this attachment, ahead of anything read from here on.
		outageKeys.release()
		// A notice that was on screen overwrote the session's bottom row, and cm's terminal model is the
		// only thing that knows what was there. Erasing it alone would leave a blank row where a prompt or
		// a status line belongs, so the position is dropped and the attachment repaints, which is the same
		// move a detected output gap makes for the same reason. The cost is that output which scrolled past
		// during the outage is not replayed, and that is the right trade at this point: the outage lasted
		// longer than reconnectQuietPeriod, and a correct screen beats a complete one.
		if notice.clear() {
			resumeFrom = nil
		}

		// The answer this terminal has already given, carried into this connection's Open. Sticky because a
		// client outlives its connections: reporting it only where it arrived meant every attach after a
		// restart or a switch said "cannot draw", and the exchange being settled meant nothing asked again.
		opts.terminalGraphics = gfxProbe.drawsImages()
		// And asked again when there is no answer. See graphicsProbe.shouldAsk for the three cases, and for why
		// a resume asks at all: a client that has never asked and only ever resumes would otherwise be treated
		// as unable to draw images for the rest of its life.
		if gfxProbe.shouldAsk(tty.IsTerminal(), !opts.NoRestore, resumeFrom != nil) {
			gfxProbe.ask(opts.screen, log)
		}

		// Said again on every connection, not only the first. A parent keeps this in memory only, so one
		// whose server restarted has forgotten a client that is still here; announcing per connection is
		// the same reason the Open above re-sends what this client is inside of. Deduplicated by nonce on
		// the far side, so a repeat costs one sequence.
		nesting.announce()

		outcome, err := runSession(
			ctx, tty, cl, opts, ref, lastRef, &result, &resumeFrom, &pending, winch, in, &gfxProbe,
			nesting)
		if lost != nil && result.SessionID != lost.ID {
			// A session opened in place of the lost one, so there is nothing left to say.
			lost, opts.openNotice = nil, ""
		}
		gone := outcome == outcomeReconnect && result.SessionID != "" && isSessionNotFound(err)
		// Asked before the connection closes, since the answer has to come from the server that refused.
		replaced := gone && sessionReplaced(ctx, cl, result.storeInstance)
		conn.Close()
		endConn()
		log.Debug("connection ended", "outcome", outcome, "error", err)

		switch outcome {
		case outcomeSwitch:
			if movesAcross(&result) {
				return result, nil
			}
			// Remembered as an ID rather than as the reference this attempt asked for, since a name can be
			// moved by `cm bind` and the overlay's l has to come back to the same session. Only a switch
			// records one: a reconnect is the same session, and a detach ends the window's history with it.
			lastRef = paths.FormatSessionID(result.SessionID)
			// The same process, the same terminal, the same input goroutine: only the session changes.
			// Nothing is restored or re-rawed, so the screen goes straight from one session to the other,
			// and `ps` keeps showing the command this window was started with.
			ref = result.SwitchTo
			named = sessionName(ref)
			// The position belongs to the session being left, and two sessions do not share a numbering,
			// so the new one is repainted from its own screen rather than resumed.
			resumeFrom = nil
			// Input typed before the switch was meant for the session being left. Replaying it into the
			// target would type someone else's keystrokes into another shell, so it is dropped, which is
			// what replacing the process would have done anyway.
			pending = pending[:0]
			// None of these describe the attachment any more: it did not end, it is not upgrading, and
			// the target has been consumed. Cleared so a caller cannot see a half-finished switch, and so
			// "detached from ..." is not printed for a window that is still on screen.
			result.Detached, result.Upgrade, result.SwitchTo = false, false, ""
			log.Debug("switching this client to another session", "session", ref)
			continue
		case outcomeShelved:
			notice := &shelvedNotice{
				session:       result.Session,
				readOnly:      opts.ReadOnly,
				barStyle:      styleOr(opts.BarStyle, DefaultBarStyle),
				bodyStyle:     styleOr(opts.BodyStyle, DefaultBodyStyle),
				selectedStyle: styleOr(opts.SelectedStyle, DefaultSelectedStyle),
			}
			choice, err := waitShelved(ctx, tty, &opts, notice, result.SessionID, in, winch, opts.detachKeySet())
			if err != nil {
				return result, err
			}
			switch choice {
			case shelvedDetach:
				result.Exited, result.ExitCode, result.Shelved = false, 0, false
				result.Detached = true
				return result, nil
			case shelvedGone:
				return result, nil
			}
			// Restored here or elsewhere, so open it again by ID: the same Open `cm attach` sends, which revives
			// a shelved session under the rules `cm restore` uses, or attaches to it once something else has. A
			// fresh attach, since the screen is the notice's, and nothing typed is carried over.
			log.Debug("reopening a shelved session", "session", result.SessionID, "restored_here", choice == shelvedRestore)
			ref = paths.FormatSessionID(result.SessionID)
			resumeFrom = nil
			pending = pending[:0]
			result.Exited, result.ExitCode, result.Shelved = false, 0, false
			continue
		case outcomeDone:
			// Carried out so a replacement process can resume exactly here rather than repainting. Set
			// only for an upgrade: every other way of finishing is a client that is not coming back, and
			// handing out a position would invite a caller to reattach after a session ended.
			if result.Upgrade {
				result.ResumeFrom = resumeFrom
			}
			return result, err
		case outcomeReconnect:
			// A session that was never opened, refused for a reason of its own, is not something to retry.
			//
			// Retrying was silent and forever: `cm attach @deadbeef` printed nothing and sat in this loop,
			// because an ID that resolves to nothing is refused by the server rather than created, unlike a
			// name. A typo therefore hung a window with no message. Reachable only since references could
			// name an identity; before that every reference either found a session or made one.
			//
			// Scoped by both conditions rather than one. Never-opened alone would break a first attach that
			// raced a server restart, where the Open fails because the server is going away and the retry
			// is what makes it work. A closed transport is that case, and it is the same distinction
			// `cm server restart` and `cm kill` already draw on. Once a session has been opened, every
			// failure is an outage and is waited out however long it takes, which is the behavior that
			// keeps a window alive across a restart.
			if result.SessionID == "" && err != nil && !transport.IsClosed(err) {
				return result, err
			}
			// Refused while starting a session in place of a lost one, which is the same case for a window
			// that has had a session: nothing will change by asking again. A command whose directory the
			// recreated host does not have is one. A window with a terminal says so and offers to try
			// again, since the window is still where its person is looking; one without ends.
			if lost != nil && err != nil && !transport.IsClosed(err) {
				if !opts.overlayEnabled(tty) {
					return result, err
				}
				notice.clear()
				log.Info("starting a session in place of the lost one failed", "error", err)
				name, askErr := askGone(lost, serverMessage(err))
				if name == "" {
					return result, askErr
				}
				startAgain(name, lost)
				continue
			}
			// A server that answers and has no record of the session is not an outage: the record outlives
			// the shell until it expires, so nothing brings it back. Seen after a remote VM was destroyed
			// and recreated under the same ssh alias: every window on it asked the new server for an ID
			// only the old one had, every 250ms, indefinitely, with nothing on screen to say why.
			if gone {
				// A different database means the session was lost rather than ended: the host's cm state
				// was replaced under this window, as recreating a VM under the same ssh alias does. The
				// window asked for the session by name, so it is asked for by name again, which creates it
				// there just as attaching from a restored window would. Only by name, since an ID is never
				// created, and never for a follower, which must not start a shell it was only watching.
				//
				// Not asked, since every window on the host is in the same position and a prompt in each
				// after a VM rebuild is a chore rather than a choice. The new session says what happened
				// instead, in a line above its first prompt, since its screen replaces the old one with
				// nothing else to explain it.
				goneErr := &SessionGoneError{Session: result.Session, ID: result.SessionID}
				if replaced && named != "" && !opts.ReadOnly {
					log.Info("the server's database was replaced; starting the session again by name",
						"name", named, "old_session_id", result.SessionID)
					opts.openNotice = fmt.Sprintf("cm: this host's cm state was replaced; %s (%s) is gone and "+
						"this is a new session", result.Session, paths.FormatSessionID(result.SessionID))
					startAgain(named, goneErr)
					continue
				}
				notice.clear()
				log.Info("the server has no record of the session", "session_id", result.SessionID)
				// A window with a terminal stays up and offers a new session, the way the shelved notice
				// does: the window is where its person is looking, and in a kitty setup that falls back to a
				// shell, closing it left a remote window on a local one. Anything else ends with the error.
				if !opts.overlayEnabled(tty) {
					return result, goneErr
				}
				name, askErr := askGone(goneErr, "")
				if name == "" {
					return result, askErr
				}
				startAgain(name, goneErr)
				continue
			}
			// By ID from here on, which is what makes a reconnect a return to one particular session
			// rather than a fresh request for whatever a name points at now.
			//
			// Not while starting a session in place of a lost one: SessionID is still the lost one's until
			// the new one opens, and asking for it again would find nothing.
			if result.SessionID != "" && lost == nil {
				ref = paths.FormatSessionID(result.SessionID)
			}
			outage.begin(err, resumeFromValue(resumeFrom), len(pending))
			outage.report(log)
			notice.update(outage.waited(), starter.attempt(ctx, outage.waited(), time.Now()))
			if detached, waitErr := waitOutage(); detached {
				return leaveOutage()
			} else if waitErr != nil {
				return result, waitErr
			}
		}
	}
}

// SessionGoneError is a reconnect refused because the server has no record of the session it was attached
// to: removed while this client was away, or held by a server whose database has since been replaced.
type SessionGoneError struct {
	// Session is what the session was called, and ID its identity on the server that had it.
	Session string
	ID      string
}

func (e *SessionGoneError) Error() string {
	return fmt.Sprintf("session %s (%s) is gone: the server has no record of it",
		e.Session, paths.FormatSessionID(e.ID))
}

// serverMessage is what the server said in err, without the rpc framing ttrpc wraps it in.
func serverMessage(err error) string {
	msg := err.Error()
	if _, after, ok := strings.Cut(msg, "desc = "); ok {
		return after
	}
	return msg
}

// sessionName is ref when it is a name, and empty when it is an ID.
func sessionName(ref string) string {
	if _, isID := paths.SessionRef(ref); isID {
		return ""
	}
	return ref
}

// sessionReplaced reports whether the server cl reaches holds a different database than the one that issued
// the session, whose instance was issuedBy.
//
// False when either side does not say, which is a server predating instances: ending the attachment is
// right for a session removed from a server that is still the same one, and starting a shell nobody asked
// for is not, so an unknown answer takes the cautious branch.
func sessionReplaced(ctx context.Context, cl serverv1.ServerClient, issuedBy string) bool {
	if issuedBy == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := cl.Status(ctx, &serverv1.StatusRequest{})
	return err == nil && st.StoreInstance != "" && st.StoreInstance != issuedBy
}

// isSessionNotFound reports whether err is the server saying a session ID names no record.
//
// Matched on the message, for the reason transport.IsClosed is: ttrpc carries an error across the socket as
// a string. The text is store.ErrNotFound's, which every build of the server reports an unknown ID with.
func isSessionNotFound(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), "session not found")
}

// outageState tracks one disconnection, so the reconnect loop can wait indefinitely without either
// logging every routine restart or going silent through a long outage.
//
// A struct rather than a handful of locals because the two call sites in the loop, a failed dial and a
// dropped session, have to treat an outage identically. They did not before: only one of them logged,
// so a client that could not dial at all left nothing in the log, which is exactly the case that
// needed explaining.
type outageState struct {
	// everConnected distinguishes "never reached the server" from "lost the server", which get
	// opposite treatment: the first fails immediately, the second waits.
	everConnected bool
	// since is when the current outage began, zero when connected.
	since time.Time
	// reported is whether this outage has been logged, so recovery is announced only if the problem
	// was.
	reported bool
	// lastLogged is when this outage was last mentioned, for the periodic reminder.
	lastLogged time.Time
	// err, resumeFrom, and pending describe the outage for the log.
	err        error
	resumeFrom int64
	pending    int
}

// begin records that an outage is in progress, keeping the start time of the first failure.
func (o *outageState) begin(err error, resumeFrom int64, pending int) {
	if o.since.IsZero() {
		o.since = time.Now()
	}
	o.err = err
	o.resumeFrom = resumeFrom
	o.pending = pending
}

// report logs an outage that has lasted long enough to be worth mentioning, and repeats periodically.
//
// Silent below reconnectQuietPeriod, which is the whole point: a server restart takes about 450ms and
// the client recovers by itself, so logging it produced one line per session per restart and buried the
// outages that mattered. Past the quiet period the reasoning inverts, because the client holds the
// terminal while it waits and an unexplained freeze is indistinguishable from a hang.
func (o *outageState) report(log *slog.Logger) {
	if o.since.IsZero() {
		return
	}
	waited := time.Since(o.since)
	if waited < reconnectQuietPeriod {
		return
	}
	if o.reported && time.Since(o.lastLogged) < reconnectLogInterval {
		return
	}

	// Rounded, since the exact microsecond of an outage is noise and a round number is what a reader
	// compares against the restart they just did.
	log.Info("waiting for the server to return",
		"error", o.err, "waited", waited.Round(100*time.Millisecond),
		"resume_from", o.resumeFrom, "pending_bytes", o.pending)
	o.reported = true
	o.lastLogged = time.Now()
}

// waited reports how long the current outage has lasted, or zero when there is none.
func (o *outageState) waited() time.Duration {
	if o.since.IsZero() {
		return 0
	}
	return time.Since(o.since)
}

// end clears the outage, reporting recovery only when the outage itself was reported.
func (o *outageState) end(log *slog.Logger) {
	o.everConnected = true
	if o.since.IsZero() {
		return
	}
	if o.reported {
		log.Info("server returned", "outage", time.Since(o.since).Round(100*time.Millisecond))
	}
	o.since = time.Time{}
	o.reported = false
	o.lastLogged = time.Time{}
	o.err = nil
}

// sleep waits before the next attempt, or returns ctx's error if the client was cancelled.
//
// Backs off once the outage is no longer routine. Since retrying never gives up, a server that is gone
// for good would otherwise be dialled ten times a second for the life of the window; after the quiet
// period the same outage is retried once a second, which still reconnects promptly by human standards.
func (o *outageState) sleep(ctx context.Context) error {
	interval := reconnectInterval
	if !o.since.IsZero() && time.Since(o.since) >= reconnectQuietPeriod {
		interval = reconnectSlowInterval
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(interval):
		return nil
	}
}

type outcome int

const (
	// outcomeDone means the attachment is over: detached, session ended, or a real error.
	outcomeDone outcome = iota
	// outcomeReconnect means the connection dropped but the session may still exist.
	outcomeReconnect
	// outcomeSwitch means the server asked this client to show a different session.
	//
	// Its own outcome rather than a flavour of outcomeReconnect, because the two differ in everything
	// except looping: a reconnect resumes the same session from a recorded position after waiting out an
	// outage, while this attaches to another session immediately, from the top, with the position and any
	// pending input discarded. Sharing the branch would have made a switch wait out a backoff and log an
	// outage that never happened.
	outcomeSwitch
	// outcomeShelved means `cm shelve` ended the session, and this client shows the shelved notice rather
	// than exiting. See shelvedNotice.
	outcomeShelved
)

// runSession runs one connection's worth of attachment.
func runSession(
	ctx context.Context,
	tty *TTY,
	cl serverv1.ServerClient,
	opts Options,
	// ref is the session this attempt asks for: what the caller typed on the first attach, the session's
	// ID on a reconnect, and the target on a switch. Passed in rather than derived from result, so the
	// loop that knows which of the three this is decides, and this function does not have to infer it.
	ref string,
	// lastRef is the session this window was on before ref, which the overlay's l switches back to. Empty
	// until this client has switched once.
	lastRef string,
	result *Result,
	resumeFrom **uint64,
	pending *[]byte,
	winch <-chan os.Signal,
	// in is the terminal's input, shared across reconnects and suspendable so the overlay can hand the
	// terminal to a child process.
	in *terminalInput,
	// gfx is the terminal's outstanding graphics question, shared across reconnects because the terminal is
	// the same one: a reply arriving after a dropped connection still answers what was asked before it.
	gfx *graphicsProbe,
	// nesting is this client's announcement to whatever owns its stdout, shared across reconnects because
	// the fact it states is about this process. Passed in only so the session's own name can replace the
	// reference this attempt asked with, which the Open below is the first thing to know. Nil whenever there
	// is nothing to announce, and every method tolerates that.
	nesting *nestingAnnouncer,
) (outcome, error) {
	// Defaulted again rather than relied on from Attach. Attach fills this in, but this function is
	// also driven directly by its tests, which is the whole reason the loop body is separable, and a
	// nil logger there is a panic in whichever branch happens to log rather than a missing line.
	if opts.Log == nil {
		opts.Log = slog.New(discardLogHandler{})
	}
	// The single writer to the terminal, defaulted for the same reason. Every write below goes through
	// it, so nothing can reach the terminal without an ordering decision having been made.
	scr := opts.screen
	if scr == nil {
		scr = newScreen(screenDest(tty, opts), opts.Output == nil && tty.IsTerminal(), opts.Log)
	}
	// The last title written, so an unchanged one is not rewritten. Per connection rather than per
	// attachment on purpose: a reconnect repaints, and re-asserting the title once after that is right,
	// since anything could have retitled the window while the server was away.
	var lastTitle string

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Not ended by ctx, so a client interrupted by SIGTERM can still wait for the server to end the stream
	// after its Detach: see awaitStreamEnd. Ended on return instead, which is every other way out.
	streamCtx, endStream := context.WithCancel(context.WithoutCancel(ctx))
	defer endStream()
	stream, err := cl.Attach(streamCtx)
	if err != nil {
		return outcomeReconnect, err
	}

	rows, cols := tty.Size()
	xpixel, ypixel := tty.PixelSize()
	open := opts.Open(ref)
	// The policy is for the session this client asked for, so it applies until one has been opened. Every
	// Open after that is a return, not a request: a reconnect after a server restart re-sends the command,
	// and the session it reaches is the one this client created and is still running, so ERROR would refuse
	// it, and a refusal of a session already opened is waited out as an outage, forever. A switch targets a
	// session the command was never meant for.
	//
	// A resume position means the same thing from a different process. `cm clients upgrade` re-execs with
	// the original argv, command included, and the replacement's first Open is a return to the session its
	// predecessor had on screen; refused, the window would close mid-upgrade. Read from the position rather
	// than written into that argv as --if-running=attach, since the argv is what ps and a terminal's saved
	// session report from then on.
	if result.SessionID != "" || *resumeFrom != nil {
		open.IfRunning = serverv1.IfRunning_IF_RUNNING_ATTACH
	}
	open.Rows = uint32(rows)
	open.Cols = uint32(cols)
	open.XPixel = uint32(xpixel)
	open.YPixel = uint32(ypixel)
	open.ResumeFromSeq = *resumeFrom
	open.ClientInstance = opts.instance
	heartbeat := cmp.Or(opts.heartbeat, heartbeatInterval)
	open.HeartbeatMs = uint32(heartbeat / time.Millisecond)
	if err := stream.Send(&serverv1.AttachRequest{
		Event: &serverv1.AttachRequest_Open{Open: open},
	}); err != nil {
		return outcomeReconnect, err
	}

	// The server's first reply names the session and carries any state to repaint.
	first, err := stream.Recv()
	if err != nil {
		return outcomeReconnect, err
	}
	opened := first.GetOpened()
	if opened == nil {
		return outcomeDone, errors.New("server did not open the session")
	}
	result.Session = opened.Session
	result.SessionID = opened.SessionId
	result.storeInstance = opened.StoreInstance
	// Now that the session has a name, say it. The announcement made before this connection carried the
	// reference this attempt asked with, which for a pick out of `cm tui` is an ID, and an ID is what a
	// person reading the parent's location cannot use. Silent unless it changed.
	nesting.refine(opened.Session)
	// Signalled here, after Opened and before anything else is read, so a caller ordering work after the
	// attachment cannot race the first output.
	if opts.OnAttached != nil {
		opts.OnAttached()
	}

	if len(opened.Restore) > 0 {
		// Clear first so restored state is not painted over whatever the client's own shell left on
		// screen. Injected rather than written, so it is skipped for a caller taking the bytes itself: that
		// one is not painting a terminal, and an escape sequence in its stream is corruption.
		if err := scr.inject([]byte(clearSequence)); err != nil {
			return outcomeDone, err
		}
		// The session's own bytes, so tracked: a restore that ends mid-sequence must hold the next
		// injection rather than let it split what the replay started.
		if err := scr.session(opened.Restore); err != nil {
			return outcomeDone, err
		}
	}
	seq := opened.NextSeq
	*resumeFrom = &seq

	// On its own goroutine, so a loop held inline by the picker or the pager, or blocked writing to a slow
	// terminal, is not mistaken for a client that has gone. Stops when this connection ends; a send failing
	// means the stream has, which the loop below learns for itself.
	go func() {
		ticker := time.NewTicker(heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-ticker.C:
				if err := stream.Send(&serverv1.AttachRequest{
					Event: &serverv1.AttachRequest_Heartbeat{Heartbeat: &serverv1.Heartbeat{}},
				}); err != nil {
					return
				}
			}
		}
	}()

	// Flush anything typed while the server was away.
	if len(*pending) > 0 && !opts.ReadOnly {
		if err := stream.Send(&serverv1.AttachRequest{
			Event: &serverv1.AttachRequest_Input{Input: &serverv1.Input{Data: *pending}},
		}); err != nil {
			return outcomeReconnect, err
		}
		*pending = nil
	}

	// Output arrives on its own goroutine so input handling is never blocked behind a
	// slow write to the terminal.
	//
	// Delivered into a queue rather than a channel, because a channel makes this goroutine wait when the
	// loop is behind, and a ttrpc stream can no longer be left waiting: it is closed with
	// "ttrpc: stream buffer full" one second later. See outQueue.
	out := newOutQueue()
	// Closed once the stream has ended, which is what a detaching client waits for.
	streamEnded := make(chan struct{})
	go func() {
		defer close(streamEnded)
		for {
			resp, err := stream.Recv()
			out.push(outMsg{resp: resp, err: err})
			// Deliberately not watching ctx: pushing cannot block, so the only way out of this loop is the
			// stream ending, which the server does after a Detach and endStream does on return.
			if err != nil {
				return
			}
		}
	}()

	detachKeys := opts.detachKeySet()

	// Defaulted here rather than at each use, so the overlay never has to check: a Map with nothing in it
	// would silently bind no keys, and the caller that forgot to pass one is a test rather than a user.
	keys := opts.Keys
	if !keys.Bound(keymap.OverlayHelp) {
		keys, _ = keymap.Build(keymap.Overlay, nil)
	}

	ov := &overlay{
		// Through the screen, so a row cannot land inside a half-written sequence. It builds each block
		// with one write, so a paint is one injection.
		out:      injectWriter{scr},
		size:     tty.Size,
		enabled:  opts.overlayEnabled(tty),
		readOnly: opts.ReadOnly,
		// The primary of each, since these are what the bar names and what `ctrl-] q` forwards. The whole
		// set is matched by the gate below.
		prefix:  keySet(opts.PrefixKeys).primary(),
		detach:  detachKeys.primary(),
		session: result.Session,
		keys:    keys,
		// Where l goes. Held by the loop, so it survives the reconnect that rebuilds this overlay.
		lastSession: lastRef,
		canPick:     opts.OpenPicker != nil,
		canPage:     opts.OpenPager != nil,
		log:         opts.Log,

		barStyle:      styleOr(opts.BarStyle, DefaultBarStyle),
		bodyStyle:     styleOr(opts.BodyStyle, DefaultBodyStyle),
		selectedStyle: styleOr(opts.SelectedStyle, DefaultSelectedStyle),
	}
	prefixKeys := keySet(opts.PrefixKeys)
	if !ov.enabled {
		// Nothing to open, so the prefix is not intercepted either: a client painting to a pipe has no
		// overlay, and swallowing the key there would take it from the program for nothing.
		prefixKeys = nil
	}

	// The gate buffers a partial detach sequence across reads, so a CSI-encoded detach split between
	// two reads is still recognized rather than forwarded to the shell, and releases it after
	// escapeGrace so a lone escape is not withheld forever.
	sessionActions := make([]gateActionKeys, 0, len(opts.SessionKeys))
	for _, bound := range opts.SessionKeys {
		sessionActions = append(sessionActions, gateActionKeys{Action: bound.Action, Keys: bound.Keys})
	}
	gate := &inputGate{detach: detachKeys, prefix: prefixKeys, actions: sessionActions}

	// Says so when the detach key has gone to a nested client twice with nothing happening, which is the
	// only warning before the next press leaves this session instead. Same row and conditions as the outage
	// notice: a follower writing to a pipe paints nothing.
	nested := &nestedNotice{
		out:     injectWriter{scr},
		size:    tty.Size,
		enabled: opts.overlayEnabled(tty),
	}

	// A command the overlay dispatched, delivered when the child exits.
	//
	// Buffered so the goroutine that ran it cannot be left blocked on a send after this connection ended,
	// and read in the select below rather than waited for inline: a command run inline would freeze the
	// session's output for as long as it took, and `cm doctor` takes over a second.
	cmdDone := make(chan overlayCommand, 1)
	// The session list the overlay's chooser asked for, fetched the same way and for the same reason.
	listDone := make(chan overlaySessions, 1)
	// A session the overlay asked for, made the same way and for the same reason.
	newDone := make(chan overlayCreated, 1)
	// A timer exists only while the gate is holding something. Nil channels block forever, which is
	// what keeps this case out of the select the rest of the time.
	var (
		holdTimer *time.Timer
		holdC     <-chan time.Time
	)
	stopHold := func() {
		if holdTimer != nil {
			holdTimer.Stop()
			holdTimer = nil
			holdC = nil
		}
	}
	defer stopHold()

	// sendInput delivers keystrokes and reports whether the loop should give up on this connection.
	//
	// A closure rather than repeated inline, because there are now two places that send input -- a
	// read, and the grace expiring -- and the error path is the subtle half: bytes lost to a dropped
	// connection have to be carried into the reconnect rather than dropped, or a keystroke vanishes
	// exactly when the server restarts.
	sendInput := func(buf []byte) (reconnect bool) {
		if len(buf) == 0 || opts.ReadOnly {
			return false
		}
		if err := stream.Send(&serverv1.AttachRequest{
			Event: &serverv1.AttachRequest_Input{Input: &serverv1.Input{Data: buf}},
		}); err != nil {
			*pending = append(*pending, buf...)
			return true
		}
		return false
	}

	// applyOverlay carries out what the overlay decided, and reports an outcome when the attachment is
	// finishing or has to reconnect.
	//
	// In this order deliberately. Bytes the overlay forwards go first, so a key it sent to the program is
	// delivered before a repaint that would otherwise race it. A detach beats a repaint, since nothing
	// needs repainting on a screen this client is about to leave.
	applyOverlay := func(resp overlayResponse) (outcome, bool) {
		switch {
		case len(resp.Send) == 0:
		case resp.Repaint && !opts.ReadOnly:
			// Held for the reconnect rather than sent on a stream that is about to be closed.
			//
			// This was a race, and it is why the overlay's forwarded key needs saying out loud: a repaint
			// closes this connection immediately after, and a Send that has not reached the server by then
			// is gone. Measured in a real terminal, forwarding ctrl-\ to a foreground `sleep` killed it on
			// some attempts and not others, which is the worst possible failure for a key whose whole point
			// is that it reaches the program. The reconnect flushes this straight after Open.
			*pending = append(*pending, resp.Send...)
		default:
			if sendInput(resp.Send) {
				return outcomeReconnect, true
			}
		}
		if len(resp.Run) > 0 {
			if opts.RunCommand == nil {
				// A caller that wired an overlay but no runner: the keys still work, and a command says why
				// it cannot rather than appearing to do nothing.
				ov.finish("", errors.New("this client cannot run commands"))
			} else {
				// By ID rather than by the reference this attempt asked for. A name can have moved since,
				// and the ID is what the session is: see AGENTS.md on the two spellings.
				ref := paths.FormatSessionID(result.SessionID)
				args := resp.Run
				go func() {
					out, err := opts.RunCommand(ctx, ref, args)
					select {
					case cmdDone <- overlayCommand{out: out, err: err}:
					case <-ctx.Done():
					}
				}()
			}
		}
		if resp.List {
			// On this same connection, which ttrpc multiplexes, so the chooser needs no second dial. On a
			// goroutine for the reason a command is: the loop has a terminal to keep painting.
			id := result.SessionID
			go func() {
				out, err := cl.List(ctx, &serverv1.ListRequest{})
				select {
				case listDone <- overlaySessions{items: pickItemsFrom(out, id), err: err}:
				case <-ctx.Done():
				}
			}()
		}
		if resp.NewSession {
			// In this session's directory, which the list says: one request, on this connection, before the
			// Open. A failed list leaves the client's own directory, which is a session in the wrong place
			// rather than no session.
			id := result.SessionID
			rows, cols := tty.Size()
			go func() {
				var dir, space string
				if list, err := cl.List(ctx, &serverv1.ListRequest{}); err == nil {
					dir = sessionDir(list, id)
					space = sessionSpace(list, id)
				}
				ref, err := createSession(ctx, cl, newSessionOpen(opts, dir, space, rows, cols))
				select {
				case newDone <- overlayCreated{ref: ref, err: err}:
				case <-ctx.Done():
				}
			}()
		}
		if resp.OpenPicker {
			// Held inline, which stops this loop reading output for as long as somebody is looking at the
			// picker. Safe only because outQueue absorbs that: the stream is drained by a goroutine that
			// never waits on this loop, so it is not closed out from under the session, and a backlog past
			// the cap becomes the repaint below rather than a lost stream.
			//
			// The terminal goes to a child process, so this process must stop reading it first and start
			// again after: see terminalInput. The reader is shared across reconnects, which is why it is
			// suspended rather than replaced.
			in.suspend()
			chosen, err := opts.OpenPicker(ctx)
			if resumeErr := in.resume(); resumeErr != nil {
				// Nothing can be typed at the session any more, so carrying on would leave a window that
				// paints and answers nothing.
				return outcomeDone, true
			}
			switch {
			case err != nil:
				opts.Log.Warn("the session picker failed", "err", err)
			case chosen != "":
				result.SwitchTo = chosen
				opts.Log.Debug("switching to the session chosen in the picker", "target", chosen)
				return outcomeSwitch, true
			}
			// Nothing chosen, so the screen the picker covered is repainted from cm's model, which is what a
			// closing overlay does anyway.
			*resumeFrom = nil
			return outcomeReconnect, true
		}
		if resp.OpenPager {
			// Inline, for the reason the picker is: outQueue absorbs the session's output meanwhile, and
			// whatever the pager covered is repainted from cm's model afterwards.
			//
			// By ID, for the reason a command is. The ansi format is text and styling only, which is what
			// `less -R` and an editor can show; vt would put its mode and cursor state on the last page.
			hist, err := cl.History(ctx, &serverv1.HistoryRequest{
				Session: paths.FormatSessionID(result.SessionID),
				Format:  serverv1.HistoryFormat_HISTORY_FORMAT_ANSI,
			})
			if err != nil {
				opts.Log.Warn("fetching the scrollback for the pager failed", "err", err)
				*resumeFrom = nil
				return outcomeReconnect, true
			}
			in.suspend()
			// Raw mode is this client's, not the pager's: a pager started from a shell gets the shell's mode
			// and sets its own from there. Restored on the way back whatever the pager left behind.
			if err := tty.cooked(); err != nil {
				opts.Log.Warn("restoring the terminal mode for the pager failed", "err", err)
			}
			if err := opts.OpenPager(ctx, hist.GetData()); err != nil {
				opts.Log.Warn("the pager failed", "err", err)
			}
			if err := tty.raw(); err != nil {
				opts.Log.Warn("returning the terminal to raw mode failed", "err", err)
			}
			if resumeErr := in.resume(); resumeErr != nil {
				return outcomeDone, true
			}
			*resumeFrom = nil
			return outcomeReconnect, true
		}
		if resp.SwitchTo != "" {
			// The client's own switch, which keeps this process, this terminal and this input reader: see
			// outcomeSwitch. The overlay is closed by then, so nothing needs repainting first -- the target
			// session paints over the whole screen.
			result.SwitchTo = resp.SwitchTo
			opts.Log.Debug("switching from the overlay", "target", resp.SwitchTo)
			return outcomeSwitch, true
		}
		if resp.Detach {
			_ = stream.Send(&serverv1.AttachRequest{
				Event: &serverv1.AttachRequest_Detach{
					Detach: &serverv1.Detach{NoAck: true},
				},
			})
			awaitStreamEnd(streamEnded)
			result.Detached = true
			return outcomeDone, true
		}
		if resp.Repaint {
			// The rows the overlay covered held the program's content, and cm's model is the only thing that
			// knows what was there. Dropping the position and reconnecting repaints from it, which is the
			// same move the outage notice and a detected gap both make, for the same reason.
			opts.Log.Debug("repainting after the overlay closed", "session", result.Session)
			*resumeFrom = nil
			return outcomeReconnect, true
		}
		return outcomeDone, false
	}

	for {
		select {
		case cmd := <-cmdDone:
			ov.finish(cmd.out, cmd.err)

		case made := <-newDone:
			if outcome, done := applyOverlay(ov.created(made.ref, made.err)); done {
				return outcome, nil
			}

		case list := <-listDone:
			// Applied rather than only shown, because a move key decides where to go only once the list is
			// here: n, p and l all resolve against it. The chooser's answer produces nothing to apply.
			if outcome, done := applyOverlay(ov.sessions(list.items, list.err)); done {
				return outcome, nil
			}

		case <-out.wake:
			msg, ok := out.pop()
			if !ok {
				// A signal with nothing behind it, which the queue can produce when a message was taken on
				// the previous pass. Nothing to do rather than the stream having ended.
				continue
			}
			if msg.dropped {
				// The loop was behind for long enough that the backlog passed its cap, so the bytes that
				// would have established the current screen are gone. Repainting is the only recovery, and
				// it is the same move a gap in the server's log makes: drop the position so the next attach
				// is a fresh one rather than a resume.
				*resumeFrom = nil
				opts.Log.Info("output dropped while this client was behind, repainting from a fresh attach",
					"session", result.Session)
				return outcomeReconnect, nil
			}
			if msg.err != nil {
				if errors.Is(msg.err, io.EOF) {
					// The server closed the stream cleanly. Without knowing why, assume
					// the server went away and try to resume.
					return outcomeReconnect, nil
				}
				return outcomeReconnect, msg.err
			}
			if ex := msg.resp.GetExited(); ex != nil {
				result.Exited = true
				result.ExitCode = int(ex.ExitCode)
				result.Shelved = ex.Shelved
				// Shelved from somewhere else, so the window stays and offers to bring it back. Only with a
				// terminal of its own to paint, which is the overlay's condition: a follower writing to a pipe
				// ends as it would for an exit.
				if ex.Shelved && ov.enabled {
					return outcomeShelved, nil
				}
				return outcomeDone, nil
			}
			// An unsolicited Detached means `cm detach` asked this client to let go, so it leaves as
			// though the user had pressed the detach key.
			//
			// Handled here rather than left to fall through, and that is the whole reason this branch
			// exists: the server closes the stream immediately afterwards, and a clean close is otherwise
			// read as the server having gone away, which returns outcomeReconnect. The client would then
			// reattach within a second and silently undo the detach it was just asked to perform.
			//
			// Always unsolicited, since no client asks for an acknowledgement any more: every Detach
			// this client sends sets no_ack, so the server never replies to one.
			if d := msg.resp.GetDetached(); d != nil {
				result.Detached = true
				// An upgrade is a detach that comes back. The re-exec itself is left to the caller, which
				// owns the terminal and the argv this process was started with; reported here so the
				// reconnect loop stops rather than treating the close as an outage.
				result.Upgrade = d.Upgrade
				result.SwitchTo = d.SwitchTo
				if d.SwitchTo != "" {
					// Handled by looping rather than by finishing. Replacing the process would work and
					// buys nothing here: an upgrade has to exec because the point is to run a different
					// binary, while a switch runs the same one against a different session, which this
					// loop already knows how to do because it is what a reconnect is.
					return outcomeSwitch, nil
				}
				return outcomeDone, nil
			}
			if h := msg.resp.GetHosting(); h != nil {
				// Something attached from inside this session, or the last such client left. While one is
				// there it reads its input from this session's pty, so the detach key belongs to it: this
				// client stops intercepting and forwards the bytes, and the inner gate acts on them.
				// Pressing the key twice leaves both, innermost first.
				//
				// Set on the gate rather than acted on here, since this loop is the only reader of it and
				// the next keystroke is what the change has to affect. Anything the gate is withholding
				// stays withheld and is released by the existing grace timer, in order, ahead of whatever
				// is typed next.
				//
				// Both intercepted keys go over, whichever way the nesting was learned. An announced one is
				// less trustworthy, since no withdrawal is guaranteed, and that is answered by the escape on
				// the detach key rather than by keeping a key back: see inputGate.nestedPresses.
				// Compared including the count, so a chain losing one level is a change even though the
				// aggregate is still nested. Without that, a press that left a level looked unanswered.
				if h.Nested != gate.suspended || int(h.NestedCount) != gate.nestedCount {
					gate.setNesting(h.Nested, int(h.NestedCount))
					opts.Log.Info("detach key handed to the innermost session",
						"session", result.Session, "nested", h.Nested,
						"count", h.NestedCount, "announced_only", h.AnnouncedOnly)
				}
				if !h.Nested && nested.clear() {
					// The notice overwrote the session's bottom row and cm's model is the only thing that
					// knows what was there, so the position is dropped and this attachment repaints. Same
					// move the outage notice and a detected gap make, for the same reason.
					opts.Log.Debug("repainting after the nested-detach notice cleared", "session", result.Session)
					*resumeFrom = nil
					return outcomeReconnect, nil
				}
				continue
			}
			if im := msg.resp.GetImages(); im != nil {
				// Images for a screen this client has already painted, because its terminal answered the
				// graphics probe after Open. The bytes store and place; they paint no text, and the cells an
				// image covers hold none of their own, so nothing already on screen is disturbed.
				//
				// Injected through the one writer, which is what keeps them off a sequence boundary the
				// session is in the middle of: the same rule that exists because a window title written
				// straight to stdout once landed inside a program's SGR.
				if len(im.Data) > 0 {
					if err := scr.inject(im.Data); err != nil {
						// An image that cannot be written costs the picture and nothing else.
						opts.Log.Warn("writing late images failed", "error", err)
					}
				}
				continue
			}
			if q := msg.resp.GetQuery(); q != nil {
				// The server is asking this terminal a question it cannot answer itself: the background
				// colour, the clipboard, the window's pixel size. Written to the terminal, whose reply
				// travels back on the ordinary input path, where the server matches it to the request.
				//
				// Written to the tty rather than to opts.Output, and skipped entirely when there is no
				// terminal to ask. A caller taking bytes programmatically has no terminal behind it, so a
				// question written into that stream would corrupt what it is collecting and could never be
				// answered. The server's request then expires, which is the same outcome as today.
				if opts.Output == nil && !opts.ReadOnly {
					// Remembered before it is written, so a stream that drops between the two still re-offers
					// it: the terminal may already have answered, and that reply is what arrives after the
					// reconnect.
					opts.pending.add(q.Data)
					// Injected, so a question cannot be asked in the middle of the program's own sequence.
					if err := scr.inject(q.Data); err != nil {
						return outcomeDone, err
					}
				}
				continue
			}
			if m := msg.resp.GetMetadata(); m != nil {
				// The shell reports its title to cm rather than to the terminal, so without this a tab shows
				// the client's process name.
				//
				// Written here rather than by a caller, and injected rather than written straight out. Both
				// halves of that were the bug: cmd/cm emitted this to os.Stdout, so it bypassed the terminal
				// this package owns, and it went out the instant the metadata arrived, which put it inside
				// whatever escape sequence the session was halfway through.
				//
				// Only on a change, since the server publishes metadata whenever any of the three fields
				// moves and the terminal has no use for the same title twice. That also removes a duplicate
				// visible in a capture of the old path, which wrote the title twice per change.
				if opts.SetTitle && m.Title != "" && m.Title != lastTitle {
					lastTitle = m.Title
					if err := scr.inject([]byte("\x1b]2;" + m.Title + "\x07")); err != nil {
						return outcomeDone, err
					}
				}
				if opts.OnMetadata != nil {
					opts.OnMetadata(SessionMetadata{
						Title:      m.Title,
						Cwd:        m.Cwd,
						CwdIsLocal: m.CwdIsLocal,
					})
				}
				continue
			}
			if o := msg.resp.GetOutput(); o != nil {
				// A gap means bytes before this chunk never reached this client, so the screen it is
				// looking at was built from an incomplete stream. Continuing to write is what makes that
				// visible as corruption: the escape sequences that established the current screen may be
				// part of what was lost, so the next chunk is interpreted against state that never
				// existed. Typically the front of a sequence is missing and its remainder renders as
				// literal text.
				//
				// Repainting is the only recovery, and the server already has the mechanism: a fresh
				// attach answers with a serialized screen. So this drops the resume position and
				// reconnects, which turns the next attach into a fresh one rather than a resume.
				//
				// Only for a client that is painting a terminal. A follower streams bytes to a pipe and
				// sets NoRestore precisely because a repaint would corrupt what it is writing, so for one
				// of those a gap is a fact to report rather than something to fix. Deliberately keyed on
				// NoRestore rather than on Output being nil: both say "not painting a terminal", but
				// NoRestore is the one that says a repaint is unwanted, and it is what the server reads.
				if o.Gap && !opts.NoRestore {
					// Dropped rather than left alone. A reconnect with a position still set resumes, and
					// resuming is exactly what cannot recover a hole.
					*resumeFrom = nil
					// Worth a log line for the same reason a reconnect gets one: the client holds the
					// terminal through it, so the user sees a flicker and nothing else, and a session
					// dropping bytes repeatedly looks identical to one that never did.
					opts.Log.Info("output gap detected, repainting from a fresh attach",
						"session", result.Session, "seq", o.Seq, "bytes", len(o.Data))
					// The chunk is deliberately not written. Its bytes are in the snapshot the fresh
					// attach replays, so writing them here would paint them twice, once against the wrong
					// state.
					return outcomeReconnect, nil
				}
				if err := scr.session(o.Data); err != nil {
					return outcomeDone, err
				}
				// The session's bytes are written verbatim and never withheld, which is right, so a program
				// that draws while the overlay is up paints over it. Redrawing after each chunk means the
				// overlay heals rather than being left half erased.
				ov.repaint()
				// The position after this chunk. Stated by the server when it differs from the arithmetic, which
				// is when cm sent this client fewer bytes than the log holds: a terminal that cannot draw images
				// has them removed from its output. Adding up what arrived would then leave the position short,
				// and a reconnect would replay the image this client was spared.
				next := o.NextSeq
				if next == 0 {
					next = o.Seq + uint64(len(o.Data))
				}
				*resumeFrom = &next
				if opts.OnOutput != nil {
					// After the write, so a caller told it has reached a position can rely on the bytes up
					// to there having been delivered.
					opts.OnOutput(next)
				}
			}

		case data, ok := <-in.next():
			if !ok {
				// Input ended. When stdin is a terminal that means the window is gone, and
				// leaving is right: an owning client disconnecting without detaching is what
				// ends its session.
				//
				// When stdin is not a terminal it just means the input is exhausted, which
				// happens immediately with `< /dev/null` or a short pipe. Leaving then would
				// end the attachment before any output arrived, so keep displaying output and
				// wait for the session itself to finish.
				if tty.IsTerminal() {
					return outcomeDone, nil
				}
				in.data = nil // stop selecting on a closed channel
				continue
			}

			// The probe's answer is cm's, not the program's, so it is taken out before anything else sees
			// this chunk. Everything else passes through untouched, including a reply to a question the
			// program asked itself. See graphicsProbe.take.
			now := time.Now()
			data, answered, draws := gfx.take(data, now)
			if answered && !opts.ReadOnly {
				// Reported either way, and the no matters as much as the yes. A yes unlocks the images the
				// server is withholding; a no is what lets the server tell this terminal from one that has
				// not answered yet, which it needs before dropping a question only a drawing terminal could
				// answer. Sent before the keystrokes in this same chunk, which is the order they arrived in.
				_ = stream.Send(&serverv1.AttachRequest{
					Event: &serverv1.AttachRequest_TerminalGraphics{
						TerminalGraphics: &serverv1.TerminalGraphics{DrawsImages: draws},
					},
				})
				opts.Log.Debug("the terminal answered about drawing images", "draws", draws)
			}
			if len(data) == 0 {
				continue
			}

			// While the overlay is up it owns the keyboard, so the gate is bypassed entirely. That is what
			// makes the detach key reach the program from in there rather than detaching, and it is also why
			// the overlay has to forward what it does not recognize: nothing else is left to do it.
			if ov.active() {
				if outcome, done := applyOverlay(ov.feed(data)); done {
					return outcome, nil
				}
				continue
			}

			dec := gate.feed(data, now)
			buf := dec.Forward
			if dec.Action == gatePrefix {
				// Whatever preceded the prefix was typed at the program and goes there first, in order.
				if sendInput(buf) {
					return outcomeReconnect, nil
				}
				stopHold()
				ov.session = result.Session
				ov.open()
				// The same read can hold the action key, which is what a fast typist or a paste produces.
				if outcome, done := applyOverlay(ov.feed(dec.Rest)); done {
					return outcome, nil
				}
				continue
			}
			if dec.Action == gateOverlayAction {
				// A session key: the same action the prefix and then a key would have performed, one press
				// sooner. Whatever preceded it was typed at the program and goes there first, in order.
				if sendInput(buf) {
					return outcomeReconnect, nil
				}
				stopHold()
				ov.session = result.Session
				// Opened first, because an interactive verb has to draw: kill needs its chooser and name
				// needs its prompt. A verb that finishes on its own closes again in the same breath, so
				// nothing is left on screen that the user did not ask for.
				ov.open()
				var resp overlayResponse
				ov.perform(dec.Do, dec.Key.Name, &resp)
				ov.paint()
				if outcome, done := applyOverlay(resp); done {
					return outcome, nil
				}
				continue
			}
			if dec.Action == gateNestedWarn {
				// The key went to the inner client a second time and nothing came of it. Say so, and send
				// this press on anyway: an inner client that is merely slow is still entitled to it.
				// The spelling that was actually pressed, since the notice asks for one more press of it.
				nested.show(dec.Key)
				opts.Log.Info("the detach key is being forwarded to a nested client that is not acting on it",
					"session", result.Session)
				if sendInput(buf) {
					return outcomeReconnect, nil
				}
				continue
			}
			if dec.Action == gateDetach {
				// A notice on screen is cm's own and goes with it, so the shell does not inherit a row of
				// inverse video. Nothing repaints it here: this client is leaving.
				nested.clear()
				// Forward whatever preceded the detach so a trailing keystroke is not
				// lost, then leave.
				if len(buf) > 0 && !opts.ReadOnly {
					_ = stream.Send(&serverv1.AttachRequest{
						Event: &serverv1.AttachRequest_Input{
							Input: &serverv1.Input{Data: buf},
						},
					})
				}
				// Tell the server this was deliberate, and do not wait to hear back: nothing is at
				// risk if the message is discarded by the connection closing behind it.
				_ = stream.Send(&serverv1.AttachRequest{
					Event: &serverv1.AttachRequest_Detach{
						Detach: &serverv1.Detach{NoAck: true},
					},
				})
				awaitStreamEnd(streamEnded)
				result.Detached = true
				return outcomeDone, nil
			}

			// Rearmed from the deadline the gate reports rather than restarted here, so a run of
			// keystrokes each ending in a partial cannot postpone the release indefinitely: the
			// deadline belongs to the first byte withheld.
			stopHold()
			if deadline, holding := gate.deadline(); holding {
				holdTimer = time.NewTimer(time.Until(deadline))
				holdC = holdTimer.C
			}

			if sendInput(buf) {
				// The server went away mid-keystroke. The bytes are held for the reconnect by
				// sendInput itself.
				return outcomeReconnect, nil
			}

		case <-holdC:
			// The grace expired, so what looked like the start of a detach sequence was a keypress in
			// its own right. Almost always a lone escape.
			stopHold()
			if sendInput(gate.flush()) {
				return outcomeReconnect, nil
			}

		case err := <-in.errs:
			// EOF on a non-terminal stdin is exhausted input, not a reason to stop: the
			// session's output is still worth displaying until it ends.
			if errors.Is(err, io.EOF) && !tty.IsTerminal() {
				in.errs = nil
				continue
			}
			// A cancellation is the overlay having taken the terminal for a child process, not a failure.
			// Reporting it would end the attachment for the most ordinary reason there is.
			if interrupted(err) {
				continue
			}
			// Reading the terminal failed, which reconnecting cannot fix.
			if err != nil && !errors.Is(err, io.EOF) {
				return outcomeDone, err
			}
			return outcomeDone, nil

		case <-winch:
			if opts.ReadOnly {
				continue
			}
			rows, cols := tty.Size()
			if rows == 0 || cols == 0 {
				continue
			}
			// Pixels are re-read on every resize rather than remembered from the attach: the window
			// changing size is exactly when they change, and a font size change moves them without
			// changing the cell count at all.
			xpixel, ypixel := tty.PixelSize()
			if err := stream.Send(&serverv1.AttachRequest{
				Event: &serverv1.AttachRequest_Resize{
					Resize: &serverv1.Resize{
						Rows: uint32(rows), Cols: uint32(cols),
						XPixel: uint32(xpixel), YPixel: uint32(ypixel),
					},
				},
			}); err != nil {
				return outcomeReconnect, nil
			}
			// Repainted at the new size rather than left where it was: the block is anchored to the bottom
			// row, and that row has moved.
			ov.repaint()

		case <-ctx.Done():
			// Interrupted, such as by SIGTERM. Detach rather than abandoning the stream, so the exit is
			// recorded as deliberate in the server's log rather than looking like a client that died.
			_ = stream.Send(&serverv1.AttachRequest{
				Event: &serverv1.AttachRequest_Detach{
					Detach: &serverv1.Detach{NoAck: true},
				},
			})
			awaitStreamEnd(streamEnded)
			result.Detached = true
			return outcomeDone, nil
		}
	}
}

// detachDrain bounds how long a detaching client waits for the server to end the stream.
//
// One local round trip in practice. Bounded so a server that has stopped answering cannot keep a client that
// is trying to leave.
const detachDrain = time.Second

// awaitStreamEnd waits, up to detachDrain, for an attach stream the client has sent a Detach on to end.
//
// When the server's Attach handler returns, ttrpc writes the stream's closing status. A client that closes its
// connection before that write makes it fail, ttrpc logs "failed sending message on channel ... broken pipe" at
// ERROR, and `cm doctor` then reports a server error for a day. `cm run -d` lost that race in 8 of 20 creates.
// NoAck already spared the server's own acknowledgement; this covers the write ttrpc makes regardless.
func awaitStreamEnd(ended <-chan struct{}) {
	t := time.NewTimer(detachDrain)
	defer t.Stop()
	select {
	case <-ended:
	case <-t.C:
	}
}

// DrainAfterDetach is awaitStreamEnd for a caller that reads the stream itself: it discards what is left of an
// attach stream after a Detach until the server ends it, or detachDrain passes.
func DrainAfterDetach(stream serverv1.Server_AttachClient) {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()
	awaitStreamEnd(ended)
}

// dial connects to the server's socket.
func dial(socketPath string) (transport.Conn, serverv1.ServerClient, error) {
	return transport.DialServer(socketPath)
}

// connect opens a connection to the server this attachment is for.
//
// One place deciding between the two, so the reconnect loop reads the same whether the server is on this
// machine or another: a remote link dropping and a local server restarting arrive here identically, as a
// dial that failed.
// detachKeySet is the detach keys, the default key when none were configured.
//
// An empty list means the caller configured none, which is the default key rather than no key: an unset
// setting must not silently remove the only way to leave a session.
func (o *Options) detachKeySet() keySet {
	keys := keySet(o.DetachKeys)
	if len(keys) == 0 {
		key, _ := ParseDetachKey(DefaultDetachKey)
		keys = keySet{key}
	}
	return keys
}

func (o *Options) connect(ctx context.Context) (transport.Conn, serverv1.ServerClient, error) {
	if o.Dial != nil {
		return o.Dial(ctx)
	}
	return dial(o.SocketPath)
}

// discardLogHandler drops every record, for a client that was given no logger.
//
// Defaulted rather than nil-checking at each use: a logger is called from the reconnect path and from
// error handling, where an extra branch per call would obscure the logic being read.
type discardLogHandler struct{}

func (discardLogHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardLogHandler) Handle(context.Context, slog.Record) error { return nil }
func (h discardLogHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h discardLogHandler) WithGroup(string) slog.Handler           { return h }

// resumeFromValue renders a resume point for a log line.
//
// A nil pointer means "wherever the server decides", which is a meaningful state rather than a missing value,
// so it is logged as -1 rather than as an empty field.
func resumeFromValue(p *uint64) int64 {
	if p == nil {
		return -1
	}
	return int64(*p)
}
