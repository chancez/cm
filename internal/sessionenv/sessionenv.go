// Package sessionenv decides which environment variables follow a client into a session, and
// renders them for a shell to apply.
//
// The problem it solves: a terminal emulator tells its child about itself through the
// environment, and those values are captured once when a session's shell starts. Reattaching
// from a new terminal, or from the same terminal after it restarted, leaves the shell holding
// values that describe a terminal that no longer exists. kitty's KITTY_LISTEN_ON is the sharp
// case, since every `kitten @` call goes through it and fails once the socket is gone.
//
// Nothing outside a process can change its environment, so the shell has to ask. cm records what
// the most recent client had and prints it on request; a shell hook applies it. This is the shape
// tmux settled on.
package sessionenv

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/chancez/cm/internal/shquote"

	"github.com/chancez/cm/internal/paths"
)

// DefaultCapture lists the variables worth following a client into a session.
//
// Deliberately a list rather than the client's whole environment. A session record lives in a
// file on disk, and a developer's environment routinely holds API tokens and credentials that
// have no business being written there. Everything here is something a terminal or session
// manager sets to describe itself, and all of it goes stale when that terminal is replaced.
//
// A trailing "*" matches by prefix.
var DefaultCapture = []string{
	// What the terminal is and how to talk to it.
	"TERM",
	"COLORTERM",
	"TERMINFO",
	"TERM_PROGRAM",
	"TERM_PROGRAM_VERSION",
	"WINDOWID",

	// Per-emulator control channels and identifiers. KITTY_LISTEN_ON is the one that motivated
	// this: it names a socket that disappears when kitty restarts.
	"KITTY_*",
	"GHOSTTY_*",
	"ITERM_*",
	"ITERM_SESSION_ID",
	"WEZTERM_*",
	"ALACRITTY_*",
	"VTE_VERSION",
	"FOOT_*",

	// Display servers, which change when a session is reattached from elsewhere.
	"DISPLAY",
	"WAYLAND_DISPLAY",

	// The ssh agent socket and connection details. Not terminal state, but stale in exactly the
	// same way and with a worse symptom: a long-lived session loses the ability to push to git.
	"SSH_AUTH_SOCK",
	"SSH_CONNECTION",
	"SSH_CLIENT",
	"SSH_TTY",

	// What cm itself sets in a session it created on another machine. Captured for two reasons beyond
	// tidiness, both of which a comment is needed for because neither is visible here.
	//
	// It goes stale exactly as the rest of this list does: a session created from another machine and
	// later attached on the host itself is no longer being watched from anywhere else, and Compute emits
	// a removal for a captured name a client does not have, so `cm get-env` retires it.
	//
	// And ServerDrops reads this list, so a server started from a shell inside a remote session drops it
	// even though ServerKeep matches cm's prefix. Otherwise every session created afterwards would claim
	// to be watched from another machine.
	ClientHostVar,
}

// ClientHostVar names the machine whose client created or last attached a session, when that machine is not
// this one.
//
// It exists because a shell on another host has no way to know it is being watched from somewhere else, and
// a prompt is the main thing that wants to know: CrossHostVars sends only the terminal and the locale, and a
// server keeps none of SSH_CLIENT, SSH_CONNECTION and SSH_TTY, so a shim cannot inherit them. The
// symptom was `cm attach --remote ssh://work` giving a prompt indistinguishable from a local one.
//
// Set only when a session is reached across machines, so presence alone is the signal and a prompt needs no
// comparison. Measured against starship 1.26.0, which is what made presence the requirement rather than a
// convenience: its hostname module takes detect_env_vars = ["SSH_CONNECTION", "CM_CLIENT_HOST"] and tests
// whether a name is set, not what it holds, so an empty value would light up a local prompt. Hence the
// variable is omitted rather than set to a placeholder when the hostname is unknown.
//
// A claim rather than an observation, which is the opposite of what SSH_CONNECTION is and is deliberate.
// sshd reports the socket it accepted because it cannot trust what a client says about itself; cm's client
// is the user's own process and a client that lied here would be lying to that user's prompt. What this
// buys is a name where an address would need one: the value survives a reconnect, where an ssh source port
// does not, and it is the same under any transport. See docs/rpc.md, and docs/ideas.md for the observed
// address a transport with a real peer could add alongside it.
//
// Deliberately absent from NoInherit. A session started from inside a remote one is on the same host and is
// reached through the same link, so inheriting this is correct rather than stale.
var ClientHostVar = paths.Env("CLIENT_HOST")

// NoInherit lists the variables a session does *not* take from the client that created it, even
// though everything else is forwarded.
//
// A denylist rather than an allow-list, which is the opposite of DefaultCapture and deliberate. The
// two answer different questions. Capture decides what gets *recorded*, so it has to be an
// allow-list: a session record is a file on disk and a developer's environment holds credentials.
// This decides what a shell is *born with*, which is not recorded anywhere, and where the useful
// default is "what the creating client had" for the same reason a subshell inherits everything.
//
// Two kinds are excluded. The dynamic linker variables, for a reason borrowed rather than invented.
// sshd defaults PermitUserEnvironment to no, and says why: it "may enable users to bypass access
// restrictions in some configurations using mechanisms such as LD_PRELOAD". These choose what code a
// process loads rather than how it behaves, which is the one category worth treating differently.
//
// The trust boundary sshd defends is absent here, since cm's client is a local process already
// running as the user, so this is closer to hygiene than to a security control. It is cheap and it
// has a precedent, where a broader denylist guessing at which names hold secrets would be neither:
// ARTIFACTORY_CLOUD_AUTH and HUBBLE_CLIENT_SECRET match a *_AUTH and *_SECRET pattern, and the next
// one would not.
//
// And cm's own process-to-process handovers, which describe one client rather than a machine or a
// preference. A shell born with one keeps it for its whole life, and every cm command run inside that
// session then reads it as if it had been handed something.
//
// A trailing "*" matches by prefix.
var NoInherit = []string{
	"LD_PRELOAD",
	"LD_LIBRARY_PATH",
	"LD_AUDIT",
	// macOS spells them differently and has more of them, and DYLD_INSERT_LIBRARIES is the direct
	// LD_PRELOAD equivalent.
	"DYLD_*",

	// Where an upgrading client leaves its output position for the process replacing it. Consumed and
	// unset by the client that reads it, so this is the second of two guards, and the cheaper one to
	// keep correct: it holds however the calling code is later reordered. A session that inherited one
	// would export a resume position to every cm command inside it, and a resume suppresses both the
	// screen repaint and the sizing.
	"CM_RESUME_FROM_SEQ",

	// Which machine's cm server a command should talk to. Set in a shell or a window so every cm inside it
	// follows, which is what makes it worth having as a variable at all, and exactly what a session must
	// not keep: `cm attach --remote ssh://work` creates a session whose shell is on work, and a shell that
	// inherited this would send every cm command run inside it back out over ssh. To a third machine if the
	// remote's own config names one, and for a remote that is this machine, into a session inside a session.
	//
	// This is the first variable that belongs here while staying *out* of noEnvFlags: binding it to the
	// --remote flag is wanted, and inheriting it is not. The two lists answer different questions.
	"CM_REMOTE",

	// The space a created session goes in, as the --space flag reads it. Not exported by cm, which leaves the
	// parent's space to the server through inside_session, but a window may set it for its own cm attach.
	// A shell that inherited it would put every session created inside it in that space even after this one
	// was moved elsewhere, which the server's inheritance follows and a copied variable cannot.
	"CM_SPACE",
}

// CrossHostVars lists the variables a session created on *another machine* is given.
//
// Almost nothing, and that is sshd's posture rather than a shortcoming. A shell on another host builds its
// own PATH, HOME, SHELL and the rest from that machine's login; handing it this one's would put a macOS
// PATH in front of a Linux shell and point HOME at a directory that is not there. What the remote genuinely
// cannot know is the terminal the bytes will be drawn by, which is here, so that is what crosses.
//
// The locale variables are on sshd's own default SendEnv list, and they belong for the same reason: they
// decide what bytes a program in the session emits, and those bytes are rendered here.
//
// Two absences are deliberate. TERMINFO names a directory on this machine, so sending it points the remote
// at terminal descriptions it cannot read. And everything in DefaultCapture that names a socket --
// KITTY_LISTEN_ON, SSH_AUTH_SOCK, DISPLAY -- is a local endpoint the remote cannot reach; a kitten inside a
// remote session not being able to talk to this kitty is a known limit, and kitty's own ssh kitten is what
// solves it for anyone who needs it. The agent is the exception the server makes: a session created without
// SSH_AUTH_SOCK is given its agent link, which leads to the forwarded agent of whichever client drives it.
// See internal/sshagent.
//
// A trailing "*" matches by prefix.
var CrossHostVars = []string{
	"TERM",
	"COLORTERM",
	"TERM_PROGRAM",
	"TERM_PROGRAM_VERSION",
	"LANG",
	"LC_*",
}

// LocalOnlyVars lists the captured variables that name something on the client's own machine, which a
// client on another machine does not record.
//
// DefaultCapture records them so a shell can follow its terminal, which works while client and session share
// a machine. Across machines it hands the shell a path that is not there: `cm get-env` on a Linux host gave
// SSH_AUTH_SOCK as macOS launchd's /var/run/com.apple.launchd.*/Listeners. Left unrecorded, the diff unsets
// them instead, which is the right answer for a socket the shell cannot reach. SSH_AUTH_SOCK is then set
// back by the server to the session's agent link, the one agent path on that machine that leads to this
// client: see internal/sshagent.
//
// The SSH_ connection variables are here because they describe how this machine was reached, not how the
// session was.
var LocalOnlyVars = []string{
	"TERMINFO",
	"KITTY_LISTEN_ON",
	"DISPLAY",
	"WAYLAND_DISPLAY",
	"SSH_AUTH_SOCK",
	"SSH_CONNECTION",
	"SSH_CLIENT",
	"SSH_TTY",
}

// WithoutLocal returns captured variables less LocalOnlyVars, for a client recording them on another
// machine. The input is not modified.
func WithoutLocal(captured map[string]string) map[string]string {
	if captured == nil {
		return nil
	}
	local := NewMatcher(LocalOnlyVars)
	out := make(map[string]string, len(captured))
	for k, v := range captured {
		if !local.Match(k) {
			out[k] = v
		}
	}
	return out
}

// CrossHost returns the environment a session created on another machine takes from this client.
//
// The counterpart of Inherit, and the opposite policy: Inherit forwards everything a client has because the
// session is on the same machine and resembling its creator is the point, while this forwards a short list
// because the two machines share nothing but a terminal. See CrossHostVars.
//
// clientHost names the machine this client runs on, and is the one value cm supplies rather than forwards.
// Empty leaves it out entirely, which is what a failed os.Hostname must produce: see ClientHostVar, where
// presence is the whole signal a prompt reads.
//
// Input is KEY=VALUE entries as os.Environ produces them, and order is preserved so a spawn is reproducible.
func CrossHost(environ []string, clientHost string) []string {
	keep := NewMatcher(CrossHostVars)

	out := make([]string, 0, len(CrossHostVars)+1)
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if keep.Match(k) {
			out = append(out, kv)
		}
	}
	if clientHost != "" {
		out = append(out, ClientHostVar+"="+clientHost)
	}
	return out
}

// Inherit returns the environment a newly created session takes from its client: everything the
// client has, less NoInherit.
//
// Applied once when the shim spawns the shell and never afterwards, which is the whole model. That
// is not a limitation to work around: a terminal split freezes its environment at creation too, and
// picking up a changed shell config by closing a window and opening a new one is the normal
// workflow. `cm get-env` covers the genuinely different case, where a terminal is replaced under a
// shell that is already running.
//
// Input is KEY=VALUE entries as os.Environ produces them, and order is preserved so a spawn is
// reproducible. Entries without '=' are skipped rather than guessed at.
//
// CM_SESSION needs no special case here even though a client inside a session has it: the shim
// appends its own after this, and exec keeps the last occurrence of a name, so a forwarded value
// cannot make a session claim to be its parent.
func Inherit(environ []string) []string {
	skip := NewMatcher(NoInherit)

	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if skip.Match(k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Matcher decides whether a variable should be captured.
type Matcher struct {
	exact    map[string]struct{}
	prefixes []string
}

// NewMatcher builds a matcher from patterns, where a trailing "*" matches by prefix.
func NewMatcher(patterns []string) *Matcher {
	m := &Matcher{exact: make(map[string]struct{}, len(patterns))}
	for _, p := range patterns {
		if strings.HasSuffix(p, "*") {
			m.prefixes = append(m.prefixes, strings.TrimSuffix(p, "*"))
			continue
		}
		m.exact[p] = struct{}{}
	}
	return m
}

// Match reports whether a variable name should be captured.
func (m *Matcher) Match(name string) bool {
	if _, ok := m.exact[name]; ok {
		return true
	}
	for _, p := range m.prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// Capture selects the variables to record from a client's environment.
//
// Input is KEY=VALUE entries as os.Environ produces them. Entries without '=' are skipped rather
// than guessed at.
func Capture(environ []string, m *Matcher) map[string]string {
	out := make(map[string]string)
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if m.Match(k) {
			out[k] = v
		}
	}
	return out
}

// ServerKeep lists the variables a server keeps from the process that started it. Everything else is
// dropped.
//
// An allow-list, because a server outlives the process that started it and every shim inherits what it
// holds. A shim layers the creating client's values *over* the server's, so a name the client does not
// have is never overwritten and reaches the shell. A server is started by whatever ran the first cm
// command after a boot, a `cm upgrade`, or a restart, and that process has no reason to resemble a fresh
// login.
//
// Not a denylist, because the next leak never has a name on one. A server started from a shell inside an
// SSH session held SSH_CLIENT, SSH_CONNECTION and SSH_TTY, and every session created afterwards looked
// like an SSH login. Dropping DefaultCapture fixed that one; then a server restarted by `cm upgrade` from
// a claude session held CLAUDECODE, CLAUDE_PID and CLAUDE_CODE_SESSION_ID, none of them terminal state,
// and every session created over the next 14 hours ran claude as a child of an agent that had exited.
// Claude stopped saving transcripts in them. Both survive a server restart, since a restart is spawned
// from a shell that has the values by then.
//
// What is kept is what the server and shim read themselves, and what a shell needs when no client is on
// the same machine to supply it: a session created over --remote gets only CrossHostVars, so the rest of
// its environment is this list. PATH because a shim runs ps and pgrep. HOME, TMPDIR and the XDG
// directories because they locate cm's config, state and runtime directory. SHELL because it is the
// default command.
//
// A trailing "*" matches by prefix.
var ServerKeep = []string{
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"PATH",
	"TMPDIR",
	"TZ",
	"LANG",
	"LC_*",
	"XDG_CONFIG_HOME",
	"XDG_CONFIG_DIRS",
	"XDG_DATA_HOME",
	"XDG_DATA_DIRS",
	"XDG_STATE_HOME",
	"XDG_CACHE_HOME",
	"XDG_RUNTIME_DIR",
	// cm's own: the runtime, state and config overrides, and the test hooks an instrumented build reads.
	// The ones describing a client or a session are removed below, since a prefix cannot exclude them.
	paths.Env("*"),
}

// ServerDrops returns the names in environ a server must not hold. See ServerKeep.
//
// cm's variables that describe one client rather than the machine are dropped even though ServerKeep
// matches them by prefix: CM_SESSION names a session, and the cm names in DefaultCapture and NoInherit
// are already marked as belonging to a client.
//
// Names are returned sorted and deduplicated, so a caller can log them and a test can assert on them.
func ServerDrops(environ []string) []string {
	keep := NewMatcher(ServerKeep)
	client := NewMatcher(append(slices.Clone(DefaultCapture), NoInherit...))
	seen := make(map[string]struct{}, len(environ))
	var names []string
	for _, kv := range environ {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if keep.Match(k) && !client.Match(k) && k != paths.SessionEnv() {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// Format selects how variables are rendered.
type Format int

const (
	// FormatPlain prints KEY=VALUE lines, with removals as "-KEY".
	//
	// The default because it is unambiguous and parseable, and because emitting shell code by
	// default would pick a shell for the user. tmux always emits POSIX, which is broken in fish
	// on every count: a bare assignment is a per-command prefix there, export is not a builtin,
	// and unset is `set -e`.
	FormatPlain Format = iota
	// FormatPosix prints code for sh, bash, and zsh to eval.
	FormatPosix
	// FormatFish prints code for fish to eval.
	FormatFish
)

// ParseFormat resolves a format name.
//
// Shell detection is deliberately absent. $SHELL is the user's login shell, not the shell
// running inside the session, and those differ whenever someone starts a different one, which is
// exactly when guessing wrong is most confusing.
func ParseFormat(name string) (Format, error) {
	switch name {
	case "", "plain":
		return FormatPlain, nil
	case "posix", "sh", "bash", "zsh":
		return FormatPosix, nil
	case "fish":
		return FormatFish, nil
	default:
		return FormatPlain, fmt.Errorf("unknown format %q, want plain, posix, or fish", name)
	}
}

// Diff describes how a session's recorded environment differs from what a shell currently has.
type Diff struct {
	// Set holds variables to assign.
	Set map[string]string
	// Unset names variables the client no longer has.
	//
	// Tracking removals matters as much as tracking values. A variable that vanished, rather than
	// changed, keeps its old value if only assignments are emitted, and a stale socket path is
	// worse than an absent one: a client tries to connect and fails instead of falling back.
	Unset []string
}

// Compute compares a session's recorded environment against a shell's current one.
//
// known is the set of names cm manages, so a variable absent from recorded but present in current
// is reported for unsetting only if cm would have captured it. Without that, every unrelated
// variable in the shell would look like a removal.
func Compute(recorded, current map[string]string, m *Matcher) Diff {
	d := Diff{Set: make(map[string]string)}

	for k, v := range recorded {
		if cur, ok := current[k]; !ok || cur != v {
			d.Set[k] = v
		}
	}
	for k := range current {
		if !m.Match(k) {
			continue
		}
		if _, ok := recorded[k]; !ok {
			d.Unset = append(d.Unset, k)
		}
	}
	sort.Strings(d.Unset)
	return d
}

// Render writes a diff in the requested format.
func Render(d Diff, f Format) string {
	names := make([]string, 0, len(d.Set))
	for k := range d.Set {
		names = append(names, k)
	}
	sort.Strings(names)

	var b strings.Builder
	switch f {
	case FormatPosix:
		for _, k := range names {
			fmt.Fprintf(&b, "export %s=%s\n", k, shquote.POSIX(d.Set[k]))
		}
		for _, k := range d.Unset {
			fmt.Fprintf(&b, "unset %s\n", k)
		}
	case FormatFish:
		for _, k := range names {
			fmt.Fprintf(&b, "set -gx %s %s\n", k, shquote.Fish(d.Set[k]))
		}
		for _, k := range d.Unset {
			fmt.Fprintf(&b, "set -e %s\n", k)
		}
	default:
		for _, k := range names {
			fmt.Fprintf(&b, "%s=%s\n", k, d.Set[k])
		}
		// A leading '-' marks a removal, which is how tmux distinguishes them and keeps the
		// output one value per line.
		for _, k := range d.Unset {
			fmt.Fprintf(&b, "-%s\n", k)
		}
	}
	return b.String()
}
