// Package paths resolves the runtime, state, and log locations cm uses, and is the
// single place the binary's name appears. Renaming the project means editing Name here
// rather than hunting through socket paths, env var prefixes, and state directories.
package paths

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Name is the binary name, and the stem of every path and env var derived from it.
const Name = "cm"

// EnvPrefix prefixes every environment variable cm reads or exports, e.g. CM_SESSION.
var EnvPrefix = strings.ToUpper(Name) + "_"

// Env returns the name of a cm environment variable, so callers spell the suffix only.
func Env(suffix string) string {
	return EnvPrefix + suffix
}

// SessionEnv names the variable exported into a session's shell, holding its session
// name. Its presence is how a process knows it is running inside cm.
func SessionEnv() string {
	return Env("SESSION")
}

// DirOrigin names which rule resolved a directory, for reporting.
//
// Recorded because it cannot be worked out afterwards: every branch below produces an absolute path, so a
// value that came from XDG_STATE_HOME and one that came from the built-in default are indistinguishable once
// resolved. `cm config` reports where each setting came from, and without this it reported "default" for a
// path XDG had chosen.
type DirOrigin struct {
	// Runtime and State name the source of each directory: an environment variable name, or "default".
	Runtime string
	State   string
}

// OriginDefault is the origin string for a built-in default.
const OriginDefault = "default"

// Dirs holds the resolved directories for a cm instance. Keeping them in one struct
// lets tests point an entire instance at a temporary directory.
type Dirs struct {
	// Runtime holds sockets: the server's, and one per shim. It doubles as a registry
	// of shims that the server can discover without consulting the database.
	Runtime string
	// State holds the sqlite database and per-session output logs. Unlike Runtime it is
	// meant to survive a reboot.
	State string
}

// Default resolves the directories from the environment.
//
// Runtime prefers XDG_RUNTIME_DIR, falling back to a uid-qualified directory under
// TMPDIR. The uid qualifier matters: a shared /tmp path would collide between users and
// let one user's socket shadow another's.
//
// Resolution is deliberately narrow. zmx supports a chain of four locations and the
// result is that a process started without TMPDIR set lands somewhere its own `list`
// cannot see. A single override is easier to reason about.
func Default() (Dirs, error) {
	d, _, err := DefaultWithOrigin()
	return d, err
}

// DefaultWithOrigin is Default, and also reports which rule chose each directory.
//
// Separate from Default so the common caller stays a two-value call, since only `cm config` needs the origin.
//
// Sockets stay under TMPDIR rather than moving to XDG_DATA_HOME, which was considered and rejected. The
// runtime directory holds nothing but sockets -- server.sock and one shim-NAME.sock per session, verified --
// and an abandoned socket in a temp directory is swept for free, where one in a persistent directory
// accumulates. cm copes with stale sockets either way, binding over them and reporting them through doctor,
// but self-cleaning is worth more than the 25 bytes of extra session-name budget a shorter path would buy.
// XDG_RUNTIME_DIR is honoured because that is freedesktop's directory for exactly this, and it is unset on
// macOS.
func DefaultWithOrigin() (Dirs, DirOrigin, error) {
	var (
		d      Dirs
		origin DirOrigin
	)

	if root := os.Getenv(Env("RUNTIME_DIR")); root != "" {
		d.Runtime = root
		origin.Runtime = "$" + Env("RUNTIME_DIR")
	} else if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		d.Runtime = filepath.Join(xdg, Name)
		origin.Runtime = "$XDG_RUNTIME_DIR"
	} else {
		tmp := os.TempDir()
		d.Runtime = filepath.Join(tmp, fmt.Sprintf("%s-%d", Name, os.Getuid()))
		origin.Runtime = OriginDefault
	}

	if root := os.Getenv(Env("STATE_DIR")); root != "" {
		d.State = root
		origin.State = "$" + Env("STATE_DIR")
	} else if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		d.State = filepath.Join(xdg, Name)
		origin.State = "$XDG_STATE_HOME"
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return Dirs{}, DirOrigin{}, fmt.Errorf("resolving home directory: %w", err)
		}
		d.State = filepath.Join(home, ".local", "state", Name)
		origin.State = OriginDefault
	}

	return d, origin, nil
}

// Ensure creates the directories, owner-only. The sockets inside grant control of a
// shell, so the permissions are the access control.
func (d Dirs) Ensure() error {
	for _, dir := range []string{
		d.Runtime, d.State, d.logDir(),
		d.ServerLogDir(), d.ClientLogDir(), d.ShimLogDir(),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
	}
	return nil
}

// ServerSocket is the path clients connect to.
func (d Dirs) ServerSocket() string {
	return filepath.Join(d.Runtime, "server.sock")
}

// DiagnosticsSocket is where one cm process serves its profiles and flight recorder, when `[debug] pprof`
// or `[debug] flight_recorder` is on. role is "server", a session ID for its shim, or "client-<pid>". See
// internal/profiling.
func (d Dirs) DiagnosticsSocket(role string) string {
	return filepath.Join(d.Runtime, "debug-"+role+".sock")
}

// ShimSocket is the path the server uses to reach one session's shim.
//
// Callers must validate the name first: it becomes a filename, so an unchecked name
// could place a socket outside Runtime, or make stale-socket cleanup delete an
// arbitrary file. See ValidateSessionName.
func (d Dirs) ShimSocket(session string) string {
	return filepath.Join(d.Runtime, "shim-"+session+".sock")
}

// AgentSocketPrefix and AgentSocketSuffix bracket a session ID in AgentSocket's name, so a sweep can find
// every one.
const (
	AgentSocketPrefix = "agent-"
	AgentSocketSuffix = ".sock"
)

// AgentSocket is the ssh agent socket a session created from another machine is given as SSH_AUTH_SOCK: a
// symlink the server points at the agent of whichever client is driving the session. See internal/sshagent.
//
// Takes an ID, which is validated on allocation, for the reason ShimSocket's caller must validate a name.
func (d Dirs) AgentSocket(session string) string {
	return filepath.Join(d.Runtime, AgentSocketPrefix+session+AgentSocketSuffix)
}

// ForwardSocketPrefix starts ForwardSocket's name, which is the prefix, a session ID, '-', the variable,
// then AgentSocketSuffix. IDs hold no '-', so a sweep reads the ID back up to the first one.
const ForwardSocketPrefix = "fwd-"

// ForwardSocket is the link a session is given for a socket a client forwards besides its agent, named by
// the variable a program finds it through, such as FNOX_FORWARD_SOCK. See serverv1.Open.forwards.
func (d Dirs) ForwardSocket(session, variable string) string {
	return filepath.Join(d.Runtime, ForwardSocketPrefix+session+"-"+variable+AgentSocketSuffix)
}

// ServerStartErr is where a server spawned in the background has its stderr captured.
//
// In the runtime directory rather than alongside the logs, and for two reasons. It is about one attempt to
// start rather than about a running server, so it belongs with the socket that attempt was racing for and
// disappears with it. And logs/server is scanned by `cm doctor`, which would have to learn to ignore a file
// that is not a diagnostic log.
//
// Nothing here rotates it: it is truncated by each start, and it holds a few lines at most, because a
// server that gets far enough to serve logs to its log file instead.
func (d Dirs) ServerStartErr() string {
	return filepath.Join(d.Runtime, "server-start.err")
}

// ServerStopped marks a server that exited because it was asked to, rather than one that died.
//
// The distinction exists for the clients. A client that loses its server keeps reconnecting, and it may
// start a replacement, because a server that crashed leaves every attached window frozen with a live shell
// behind it and nothing else recovers that. A server that was *told* to stop must stay stopped: restoring a
// database snapshot and running one in the foreground both need no server, and clients racing to start one
// would defeat both.
//
// A file in the runtime directory rather than a message on the wire, for three reasons. It reaches clients
// that attach after the stop, which a message cannot. It survives the process, which is the point. And it
// self-heals, because a starting server removes it, so a stale marker cannot suppress recovery forever.
//
// In the runtime directory, so a reboot clears it along with the sockets: a stop is about this boot.
func (d Dirs) ServerStopped() string {
	return filepath.Join(d.Runtime, "server-stopped")
}

// Database is the sqlite file holding session metadata.
func (d Dirs) Database() string {
	return filepath.Join(d.State, Name+".db")
}

func (d Dirs) logDir() string {
	return filepath.Join(d.State, "logs")
}

// Diagnostic logs live in a subdirectory per process type: logs/server, logs/client, logs/shim.
//
// Separated because there are three kinds of writer and the flat layout made them hard to tell apart by
// filename alone, which is what doctor's scanner had to do. It also keeps session *output* -- which sits
// directly in logs/ and is a different thing entirely -- from being mistaken for a diagnostic log.
const (
	serverLogSubdir = "server"
	clientLogSubdir = "client"
	shimLogSubdir   = "shim"
)

// ServerLogDir, ClientLogDir, and ShimLogDir are where each kind of diagnostic log lives.
//
// Exported so the scanner enumerates a directory rather than pattern-matching filenames, and so a caller
// adding a log has one place to look.
func (d Dirs) ServerLogDir() string { return filepath.Join(d.logDir(), serverLogSubdir) }
func (d Dirs) ClientLogDir() string { return filepath.Join(d.logDir(), clientLogSubdir) }
func (d Dirs) ShimLogDir() string   { return filepath.Join(d.logDir(), shimLogSubdir) }

// ServerLog is the server's diagnostic log.
func (d Dirs) ServerLog() string {
	return filepath.Join(d.ServerLogDir(), "server.log")
}

// ClientLog is the shared diagnostic log for every client.
//
// One file rather than one per client. A client is a short-lived process and there can be many -- one per
// attached window -- so a file each would accumulate without bound for diagnostics that are usually read
// only when something is wrong. Which client wrote a line is recorded as structured fields instead, so
// slog's output stays filterable: pid identifies the process, and boot identifies the boot it belongs to,
// since pids are reused and a log outlives a reboot.
func (d Dirs) ClientLog() string {
	return filepath.Join(d.ClientLogDir(), "client.log")
}

// ShimLog is one session's shim diagnostic log.
//
// Separate from the session's output log: this records what the shim did, while that records what the
// shell printed. Conflating them would make the output unreadable and the diagnostics unparseable.
//
// One file per session rather than shared, unlike clients: a shim lives as long as its session, there is
// exactly one per session, and its name is the obvious way to find it.
func (d Dirs) ShimLog(session string) string {
	return filepath.Join(d.ShimLogDir(), session+".log")
}

// SessionLog is the append-only output log for one session. Terminal output goes here
// rather than into sqlite: it is high-volume, written sequentially, and only ever read
// back in order.
//
// Directly in logs/ rather than a subdirectory, because it is not a diagnostic log: it is what the shell
// printed, and the subdirectories are for what cm's own processes recorded.
func (d Dirs) SessionLog(session string) string {
	return filepath.Join(d.logDir(), session+".log")
}

// SessionLogDir is the segmented output log for one session, which current shims write. SessionLog
// is the single file an older shim writes, and a session it persisted keeps that path in its record.
func (d Dirs) SessionLogDir(session string) string {
	return filepath.Join(d.logDir(), session+".log.d")
}
