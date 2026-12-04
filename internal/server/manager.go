package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chancez/cm/internal/cmlog"
	"github.com/chancez/cm/internal/fault"
	"github.com/chancez/cm/internal/graphics"
	"github.com/chancez/cm/internal/osc"
	"github.com/chancez/cm/internal/paths"
	"github.com/chancez/cm/internal/progstatus"
	"github.com/chancez/cm/internal/seq"
	"github.com/chancez/cm/internal/seqlog"
	"github.com/chancez/cm/internal/spaces"
	"github.com/chancez/cm/internal/sshagent"
	"github.com/chancez/cm/internal/store"
	"github.com/chancez/cm/internal/tags"
	"github.com/chancez/cm/internal/termmodes"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
	shimv1 "github.com/chancez/cm/proto/cm/shim/v1"
)

// shimReadyTimeout bounds how long to wait for a freshly spawned shim to bind its socket.
const shimReadyTimeout = 10 * time.Second

// implicitPrefix names sessions the server allocates, as opposed to those a user names.
// Keeping them in one namespace makes them easy to list and reap.
const implicitPrefix = "s"

// replayTimeout bounds rebuilding an adopted session's screen.
//
// A bound rather than none: the shim is a local socket delivering bytes it already holds, so this is
// fast, but a wedged shim must not stop the server from starting. Losing one session's scrollback is
// better than never accepting clients.
const replayTimeout = 10 * time.Second

// NewTerminalFunc builds the terminal model for a session.
//
// Injected rather than imported so the server can be built and tested without the cgo
// terminal emulator, and so a nil-returning implementation still yields a working
// multiplexer minus screen restore.
type NewTerminalFunc func(rows, cols uint16) (Terminal, error)

// Manager owns the session registry and the shims behind it.
type Manager struct {
	dirs paths.Dirs
	// home is where a session asked for no directory starts, see shimArgs; empty when it cannot be read.
	home  string
	store *store.Store
	// cursors holds the history walks clients have open. See HistoryPage.
	cursors historyCursors
	// selfExe is the binary re-executed to spawn a shim. Resolved once at startup: if the
	// binary is replaced or removed later, a stale path is better than failing to spawn,
	// and it keeps every shim in a server's lifetime consistent.
	selfExe     string
	newTerminal NewTerminalFunc
	// persist decides which sessions survive a reboot and what happens when one is revived. Nil
	// disables persistence entirely, which is the default.
	persist *PersistPolicy
	// closePolicy is what `cm close` does; see ClosePolicy.
	closePolicy ClosePolicy
	// log records what the manager does. Never nil, so callers do not have to check.
	log *slog.Logger
	// shimLogRetention is how long an exited shim's diagnostic log is kept. Zero disables pruning.
	//
	// Separate from the PersistPolicy despite both being retention, because this one applies whatever
	// persistence is set to: a shim log is written for every session, and gating it on persist.enabled
	// is the mistake that left a default install with no expiry at all.
	shimLogRetention time.Duration
	// dbBackupRetention is how long a snapshot taken before a schema migration is kept.
	dbBackupRetention time.Duration
	// resizePolicy is applied to every session created or adopted. Empty behaves as ResizeLeader.
	resizePolicy ResizePolicy
	// socketInode is the inode of the server socket as bound at startup, or zero when unknown.
	//
	// Recorded so the server can tell that its own socket path no longer refers to it, which happens when the
	// runtime directory is deleted underneath a running server: it keeps listening on an inode nothing can
	// name, and every later command starts a second server. Comparing the path's inode is the only way to
	// detect that from the inside, since dialing the path reaches whichever server holds it now.
	socketInode uint64
	// version is what this server reports as its build. Held as a field rather than read from paths.Version
	// at each use so a test can set up a mismatch by construction, instead of through an environment
	// variable and a subprocess. Empty means paths.Version, which is what the real server leaves it as.
	version string
	// configPath is the config file this server resolved. See SetConfigPath.
	configPath string

	mu sync.Mutex
	// reportedUnreachable records that this server has already logged being unreachable, so the periodic
	// check reports each transition once instead of on every tick.
	reportedUnreachable bool
	sessions            map[string]*Session
}

// PersistPolicy decides which sessions survive a reboot and how they come back.
//
// Passed in rather than read from config here, so the manager and its tests do not depend on the
// config package or on a file existing.
type PersistPolicy struct {
	// Matches reports whether a session name persists by configuration alone.
	Matches func(name string) bool
	// Limits bounds a persisted log.
	Limits seqlog.FileLimits
	// OnRestore is what to do when a dead session with saved content is attached to.
	OnRestore RestoreAction
	// CommandIsSafeToRerun reports whether a recorded command may be re-run without the session
	// having asked. Matches the program name only, so it is a convenience rather than a guarantee.
	CommandIsSafeToRerun func(argv []string) bool
	// ExpireAfter removes a dead persisted session after this long.
	ExpireAfter time.Duration
	// ForgetUnpersistedAfter removes an ended session nobody asked to persist after this long.
	//
	// Separate from ExpireAfter, and much shorter. Such a session is finished business: either it
	// saved nothing, or it saved output only so `cm run` could show it, which is wanted for seconds
	// rather than days. Sharing the persisted lifetime means every short command a user runs stays in
	// `cm list` for a week, which makes the command useless.
	ForgetUnpersistedAfter time.Duration
}

// RestoreAction is what happens when a dead session with saved content is attached to.
type RestoreAction string

const (
	// RestoreShell starts a fresh shell in the recorded directory.
	RestoreShell RestoreAction = "shell"
	// RestoreNone replays the content and starts nothing.
	RestoreNone RestoreAction = "none"
	// RestorePrefill starts a shell with the declared resume command typed on its prompt and not run.
	RestorePrefill RestoreAction = "prefill"
	// RestoreCommand re-runs the recorded command verbatim, or types the declared resume command into the
	// new shell and runs it.
	RestoreCommand RestoreAction = "command"
)

// IfRunning is what an Open carrying a command does when its session is already running. See
// serverv1.IfRunning, which this mirrors so the manager does not depend on the wire types.
type IfRunning int

const (
	// IfRunningAttach attaches and does not run the command. The zero value, because it is what an Open
	// did before the choice existed, and so what an older client and every internal caller still get.
	IfRunningAttach IfRunning = iota
	// IfRunningError refuses, saying the session is running and the command was not run.
	IfRunningError
)

// RunningSessionError reports an Open refused because its session is already running and the caller
// asked for that to be an error rather than an attach that silently drops the command.
type RunningSessionError struct {
	// Ref is the reference the caller gave, so the message names what they typed.
	Ref string
}

func (e *RunningSessionError) Error() string {
	return fmt.Sprintf("session %s is already running, so the command was not run "+
		"(attach without a command, or pass --if-running=attach to attach anyway)", e.Ref)
}

// NewManager creates a manager. Call Reconcile before serving clients.
func NewManager(dirs paths.Dirs, st *store.Store, newTerminal NewTerminalFunc) (*Manager, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolving own path for shim spawning: %w", err)
	}
	home, _ := os.UserHomeDir()
	return &Manager{
		dirs:        dirs,
		home:        home,
		store:       st,
		selfExe:     exe,
		newTerminal: newTerminal,
		sessions:    make(map[string]*Session),
		log:         cmlog.Discard(),
	}, nil
}

// SetResizePolicy sets which client owns a session's size. Applies to sessions created or adopted
// after this call, which in practice means all of them, since it is set before serving.
func (m *Manager) SetResizePolicy(p ResizePolicy) { m.resizePolicy = p }

// SetLogger installs a logger. A discarding logger is used until one is set, so nothing has to
// nil-check.
func (m *Manager) SetLogger(l *slog.Logger) {
	if l != nil {
		m.log = l
	}
}

// ClosePolicy is what `cm close` does to a session no other window shows. The zero value is the default:
// shelve an idle one, detach a busy one.
type ClosePolicy struct {
	// KillIdle ends an idle session rather than shelving it.
	KillIdle bool
	// KillBusy ends a busy session rather than detaching it.
	KillBusy bool
}

// SetClosePolicy sets what `cm close` does. See ClosePolicy.
func (m *Manager) SetClosePolicy(p ClosePolicy) { m.closePolicy = p }

// SetPersistPolicy enables persistence.
func (m *Manager) SetPersistPolicy(p *PersistPolicy) { m.persist = p }

// SetShimLogRetention sets how long an exited shim's diagnostic log is kept. Zero disables pruning.
func (m *Manager) SetShimLogRetention(d time.Duration) { m.shimLogRetention = d }

// SetDatabaseBackupRetention sets how long a pre-migration snapshot of the database is kept.
func (m *Manager) SetDatabaseBackupRetention(d time.Duration) { m.dbBackupRetention = d }

// ExpireDatabaseBackups removes pre-migration snapshots past their retention, returning how many went.
//
// Swept on a schedule rather than deleted when a migration succeeds, because a snapshot exists for a
// rollback and a rollback happens later or not at all. See store.ExpireBackups for why an age limit is the
// right bound rather than merely a convenient one.
//
// Kept out of ExpireDeadSessions for the same reason PruneShimLogs is: that walks records and deletes rows,
// while this walks files no record ever described.
func (m *Manager) ExpireDatabaseBackups(now time.Time) (int, error) {
	removed, err := store.ExpireBackups(m.dirs.Database(), m.dbBackupRetention, now)
	for _, path := range removed {
		// One line each rather than a count. There are at most a handful, and a snapshot disappearing is
		// the kind of thing someone hunting for a way to roll back needs to find evidence of.
		m.log.Info("removed a pre-migration database snapshot past its retention", "path", path)
	}
	return len(removed), err
}

// SetServerSocketInode records which socket this server is actually serving on.
//
// Called by the command that binds the listener, since only it knows. Left unset by tests and by any caller
// that serves on a socket it opened itself, in which case the check that uses it is skipped rather than
// reporting a false problem.
func (m *Manager) SetServerSocketInode(ino uint64) { m.socketInode = ino }

// SetVersion overrides the build this server reports.
//
// For tests. The behavior worth testing is what the version-skew check does when a client and server
// disagree, and the alternative ways to arrange that are both bad: building two binaries from two git tags is
// a manual procedure rather than a test, and a package-level variable would make the tests order-dependent.
// A field on the Manager is neither.
func (m *Manager) SetVersion(v string) { m.version = v }

// SetConfigPath records the config file this server resolved, for `cm doctor` to compare against the
// caller's. Empty, the default, skips the comparison.
func (m *Manager) SetConfigPath(path string) { m.configPath = path }

// Version reports the build this server identifies itself as.
//
// Falls back to paths.Version rather than storing it at construction, so a Manager built without a version
// still reports the real one and there is no way to accidentally report the empty string.
func (m *Manager) Version() string {
	if m.version != "" {
		return m.version
	}
	return paths.Version()
}

// persistsSession reports whether a session should write its output to disk.
func (m *Manager) persistsSession(name string, requested bool) bool {
	if m.persist == nil {
		return false
	}
	if requested {
		return true
	}
	return m.persist.Matches != nil && m.persist.Matches(name)
}

// Reconcile adopts sessions recorded in the database whose shims are still alive.
//
// This is what makes a server restart survivable: each recorded session is probed, and a
// reachable shim is resubscribed from the sequence number the previous server reached, so
// output produced during the gap is replayed rather than lost.
//
// A session is marked dead only on a definitive connection failure, never on a timeout. A
// busy shim that misses a probe is still holding a live shell, and discarding its record
// would orphan it permanently with no way to reach it again.
func (m *Manager) Reconcile(ctx context.Context) error {
	records, err := m.store.List(ctx)
	if err != nil {
		return fmt.Errorf("loading sessions: %w", err)
	}

	for _, rec := range records {
		if rec.State != store.StateRunning {
			continue
		}

		alive, err := probeShim(ctx, rec.ShimSocket)
		if err != nil && !alive {
			// Unreachable in a way that says nothing is listening.
			m.log.Info("session shim is gone, marking dead",
				"session", rec.ID, "socket", rec.ShimSocket, "error", err)
			state := store.StateDead
			if applyErr := m.store.Apply(ctx, rec.ID, store.Update{State: &state}); applyErr != nil {
				return fmt.Errorf("marking %s dead: %w", rec.ID, applyErr)
			}
			continue
		}

		// Resume from where the previous server stopped consuming.
		sess, err := m.adopt(ctx, rec, rec.LastSeq, rec.ClientSeq, persistedRestore{})
		if err != nil {
			// The shim answered a moment ago, so this is worth reporting but not fatal:
			// the remaining sessions should still come back.
			m.log.Warn("adopting session failed",
				"session", rec.ID, "from_seq", rec.LastSeq, "error", err)
			continue
		}
		m.log.Info("adopted session", "session", rec.ID, "from_seq", rec.LastSeq)
		m.mu.Lock()
		m.sessions[rec.ID] = sess
		m.mu.Unlock()
	}
	m.sweepAgentLinks()
	return nil
}

// probeShim reports whether a shim answers on its socket.
//
// The returned bool distinguishes "definitely not listening" from "could not tell". Only
// the former justifies declaring a session dead.
func probeShim(ctx context.Context, socket string) (alive bool, err error) {
	d := net.Dialer{Timeout: 2 * time.Second}
	deadline := time.Now().Add(socketRefusalGrace)
	for {
		conn, err := d.DialContext(ctx, "unix", socket)
		if err == nil {
			conn.Close()
			return true, nil
		}

		// A path that does not exist is the one answer worth acting on immediately, and it is the
		// common case for a shim that exited cleanly, since it unlinks its own socket.
		if socketAbsent(err) {
			return false, err
		}
		// A timeout means the shim exists but is slow, which is not something retrying improves.
		// Reported as possibly alive so a busy shim is not discarded.
		if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return true, err
		}
		// Anything else is a refusal, which a live shim with a full backlog and a stale socket file
		// both produce. Retry: the live one drains its queue and answers, the stale one never will.
		if time.Now().After(deadline) {
			// Out of patience, and nothing has answered in probeRetryWindow. Treated as not
			// listening, which is what lets a genuinely stale socket be cleaned up rather than
			// keeping a dead session alive forever.
			return false, err
		}
		select {
		case <-ctx.Done():
			// Cancelled rather than answered, so say nothing definite. Reported as possibly alive,
			// since the caller's fallback for that is to leave the session alone.
			return true, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// socketAbsent reports whether a dial error proves nothing is serving the path.
//
// Built from measurement on both platforms, because the comment this replaces asserted the opposite
// as fact and was wrong in the destructive direction. The cases, with the errno each actually gives:
//
//	                          darwin        linux
//	missing path              ENOENT        ENOENT        conclusive
//	plain file, not a socket   ENOTSOCK      ECONNREFUSED  differs
//	stale socket, no listener  ECONNREFUSED  ECONNREFUSED  ambiguous
//	live listener, queue full   ECONNREFUSED  EAGAIN        ambiguous
//
// Only a missing path is conclusive on both, so that is all this reports. ENOTSOCK is checked because
// darwin gives it and it is unambiguous there, but it must not be relied on: Linux answers
// ECONNREFUSED for a plain file, indistinguishable from a stale socket, and treating that as absence
// on darwin only would make the two platforms disagree about a destructive decision.
//
// The bottom two rows are the crux. A unix listener refuses connections once its accept queue fills:
// on darwin with the same ECONNREFUSED a dead socket gives, on Linux with EAGAIN. Measured on darwin,
// a listener with a 50ms handler under 64 concurrent dials refused 185160 of 302124 dials while
// accepting throughout; the queue fills at 128 connections there and 4097 on Linux.
//
// So neither a refusal nor EAGAIN is evidence of absence, and this returns false for both. Separating
// them has to be behavioral: a live listener resumes answering once it returns to accepting, measured
// at about 11ms, while a socket whose process is gone refuses for as long as anyone asks. That retry
// belongs to the caller, since only it knows what a wrong answer costs.
func socketAbsent(err error) bool {
	// errors.Is rather than string matching, since a dial error arrives wrapped in *net.OpError.
	// ENOTDIR covers a parent that is gone or is not a directory, which is as conclusive as ENOENT.
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// socketRefusalGrace is how long a path must refuse connections without pause before the refusal is
// believed to mean nothing is listening.
//
// Sized from measurement rather than picked: a live listener whose accept queue was deliberately
// filled became dialable again after about 11ms once it resumed accepting, so this is an order of
// magnitude above that. Small enough that a genuinely stale socket does not delay a create
// noticeably, which is the case it trades against, and both directions have a test.
const socketRefusalGrace = 250 * time.Millisecond

// adopt connects to an existing shim and starts consuming from fromSeq.
//
// The terminal model is rebuilt from the shim's retained output first. Without that step a session
// adopted after a server restart has an empty screen: the model lives in the server, so a new server
// starts with a blank one, and consuming from fromSeq only ever sees output produced from now on. The
// shim still holds the earlier bytes, so the scrollback is recoverable rather than gone.
//
// fromSeq is in the shim's numbering, since it is what the resubscribe and the history replay both ask
// the shim for. clientSeq is where the new session's client log begins, in the numbering clients see,
// and the two are not interchangeable: the prompt rewrite lengthens output, so they diverge by nine
// bytes per prompt marker. Passing fromSeq for both is what made a resuming client ask for a position
// its new server's log did not have, and the bytes in between were dropped without a word. Zero means
// "same as fromSeq", which is right for a brand new session, where nothing has been rewritten yet and
// both spaces start together.
// restoreFrom is a persisted log to seed the model from, for a session being revived after a reboot, and
// empty for an ordinary adoption. The two are alternatives rather than additions: an adopted session's
// history lives in a shim that is still running, a revived one's is on disk because its shim died with the
// machine. Both are seeded here, before newSession starts the pump, because content written to the model
// after that lands after whatever the new shell has already printed.
func (m *Manager) adopt(
	ctx context.Context, rec store.Session, fromSeq seq.Shim, clientSeq seq.Log, restore persistedRestore,
) (*Session, error) {
	term, err := m.buildTerminal(uint16(rec.Rows), uint16(rec.Cols))
	if err != nil {
		return nil, err
	}
	// Filled by the replay below and handed to the session afterwards.
	//
	// The graphics store is only useful with a model to go with it, so it is built only when there is
	// one: an adopted session has to know the images its screen refers to, and newSession builds an
	// empty store, which is right for a session being created and wrong for one being adopted.
	//
	// The OSC trackers are recovered either way, which is why the replay is no longer conditional on a
	// terminal. They read the same bytes but need nothing from the emulator, and what they carry is what
	// `cm list` prints: the command the shell reported running, its last exit status, and any report a
	// shell integration wrote into the stream. All of it went blank on every restart while the evidence
	// sat in the shim's log unread.
	rp := replayed{}
	if term != nil {
		rp.gfx = graphics.NewStore(0)
		if restore.path != "" {
			limits := seqlog.FileLimits{}
			if m.persist != nil {
				limits = m.persist.Limits
			}
			// Not fatal, but the user asked for their content back and did not get it, so this is exactly
			// the kind of silent degradation the log exists for. ErrNothingToRestore is the ordinary case
			// for a session that never persisted and is not worth a line.
			if err := seedFromPersistedLog(restore, term, rp.gfx, limits); err != nil {
				if !errors.Is(err, ErrNothingToRestore) {
					m.log.Warn("replaying persisted session failed",
						"session", rec.ID, "path", restore.path, "error", err)
				}
			} else {
				m.log.Info("restored session from disk", "session", rec.ID, "path", restore.path)
			}
		}
	}
	// Outside the block above, and after the seed from disk rather than instead of it: the persisted log
	// rebuilds a screen from before this shim, and this replays what the shim itself still holds on top.
	if err := m.replayShimHistory(ctx, rec, fromSeq, term, &rp); err != nil {
		// A screen that could not be rebuilt is worth reporting, but the session works without
		// it: only restore and history are affected, which is where this started.
		m.log.Warn("rebuilding the screen for an adopted session failed",
			"session", rec.ID, "error", err)
	}
	// A record written before client_seq existed has zero there, which is indistinguishable from a
	// session that genuinely served nothing. Falling back to fromSeq is what an upgrade wants: it
	// reproduces the old behavior for that one adoption rather than starting the log at zero, which
	// would make every subscriber look like it had missed the entire session.
	if clientSeq == 0 {
		// The one deliberate crossing between the two spaces, and the conversion is what makes it say
		// so. Wrong by the rewrite drift for this single adoption, which self-corrects on the next
		// restart, and far better than starting the log at zero.
		clientSeq = seq.Log(fromSeq)
	}
	// The trackers were drained chunk by chunk as the replay applied them, so nothing in them is applied
	// twice: see withRecoveredCommands on why leaving a report in one would republish it.
	records := recoveredRecords(rec, rp)
	// The command running when its marker has been trimmed out of the replay, from the record, which kept it
	// with its frame. A gr three days old has drawn far more than the shim retains since its OSC 133 C, so
	// `cm list` said "running" beside a title of gr. Only with no marker in the replay, since any marker is
	// newer than the record, and only for a shell known to send them: without one, nothing would ever mark
	// the command finished.
	if !rp.commands.Seen() && rec.PromptSeen && rec.Typed.Line != "" {
		rp.commands.Resume(rec.Typed.Line)
	}
	// The images the replay found, so a client attaching to this adopted session receives the transmissions
	// its screen's placements refer to. See recordGraphics, and withGraphicsStore for why this is an option.
	sess, err := newSession(rec, term, fromSeq, clientSeq,
		withRecoveredCommands(rp.commands, rp.reports, rp.statuses, records), withGraphicsStore(rp.gfx),
		withModes(rp.modes))
	if err != nil {
		if term != nil {
			term.Close()
		}
		return nil, err
	}
	fault.At(fault.AfterSessionStart)
	sess.log = m.log.With("session", rec.ID)
	// Unknown target: an adopted session's link leads wherever the last server left it, which is a client
	// that has since reconnected over a new connection, so the first client to return repoints it.
	sess.setAgentLink(m.agentLink(rec.ID), "")
	// Forward links are named for their variable, so one a shell here already holds is found again under
	// the same path when a client next offers that variable.
	sess.setForwardLinks(func(variable string) string { return m.forwardLink(rec.ID, variable) })
	// Labelled from the store, so a session adopted after a server restart is described by the name a
	// person knows it by rather than by its ID. Without this every message about an adopted session, and
	// every doctor finding, names something the user never typed.
	if names, err := m.Names(ctx, rec.ID); err == nil && len(names) > 0 {
		sess.setLabel(names[0])
	}
	sess.SetResizePolicy(m.resizePolicy)

	// Persist what the shell reports about itself, so `list` and a terminal emulator opening a
	// new window see current values rather than whatever was true at creation.
	go m.persistMetadata(sess)
	go m.persistRestore(sess)
	go m.persistPromptSeen(sess, rec.PromptSeen)
	if term != nil {
		// Only with a model: without one nothing is observed, and writing the empty list would erase what the
		// last server recorded.
		go m.persistModes(sess, rec.Modes)
	}

	go m.watch(sess)
	return sess, nil
}

// recoveredRecords decides what a session being adopted last said about itself.
//
// Two sources, and they are not equivalent. A report in the retained output is a sequence a program wrote,
// OSC 7501 or cm's own OSC 25453; a stored one may have come from `cm report`, which is an RPC and leaves
// no trace in any stream. The log wins when it has one, because it is at least as new: the stored value was
// written while the previous server read that same stream, so anything still retained either produced it
// or came after it.
//
// The guard is the interesting part. A stored report is a claim nobody retracted, which is right for a
// program still sitting there blocked and wrong for one that finished during the restart. The replayed
// OSC 133 markers settle it: a shell back at a prompt with nothing running has no program in it to be
// blocked or busy, so a report about one is stale and is dropped rather than shown. Seen matters as much
// as the state, because "no markers at all" is not "at a prompt" -- it is a shell with no integration
// loaded, or a window whose markers scrolled out, and dropping a report on that evidence would forget
// every session that does not report OSC 133.
func recoveredRecords(rec store.Session, rp replayed) progstatus.Records {
	stored := reportedFromStore(rec)
	if rp.sawStatus {
		recs := rp.records
		// The stored timestamp when the summary is the statement it describes, since that is the accurate
		// one. A different statement is one nothing recorded the time of, so the replay's time stands: it
		// is the moment cm learned of it, and the only bound available for a sequence whose write time was
		// never kept.
		if sum, ok := recs.Summary(); ok && summarize(&recs).sameStatement(stored) {
			recs.Restamp(sum.ID, stored.At)
		}
		return recs
	}

	var recs progstatus.Records
	if stored.State == "" {
		return recs
	}
	if rp.commands.Seen() && !rp.commands.State().Running {
		return recs
	}
	stored.Progress = -1
	recs.Apply(recordFromReport(stored, false))
	return recs
}

// reportedFromStore converts a stored report into the server's own shape.
func reportedFromStore(rec store.Session) Reported {
	return Reported{
		State:  rec.Reported.State,
		Detail: rec.Reported.Detail,
		Source: rec.Reported.Source,
		At:     rec.Reported.At,
	}
}

// replayed is what a replay of a shim's retained output recovered.
//
// A struct rather than more parameters because these are all answers to the same question -- what did the
// previous server know that this one has to rebuild -- and they are filled from a single pass over the
// bytes.
type replayed struct {
	// gfx holds the image transmissions the replay found, nil when there is no terminal model to go
	// with them.
	gfx *graphics.Store
	// commands and reports are the OSC trackers, left holding both the state the markers described and
	// any fragment of a sequence that was still arriving at the replay's end.
	commands osc.CommandTracker
	reports  osc.ReportTracker
	statuses osc.StatusTracker
	// records are the program status records the replay rebuilt, and sawStatus says whether it found
	// any report at all: a report followed by its own clear leaves no records and is still evidence, newer
	// than anything stored, that nothing is being reported.
	records   progstatus.Records
	sawStatus bool
	// modes follows the program's terminal modes through the replay, starting from the recorded ones the
	// replay cannot set, nil when there is no terminal model. modeWatch is its Watch. See adoptModes.
	modes     *termmodes.Tracker
	modeWatch termmodes.Watch
}

// replayShimHistory feeds a shim's retained output into a terminal model and the OSC trackers, up to
// fromSeq.
//
// Stops at fromSeq because that is where the session's own pump takes over. Replaying past it would
// write the same bytes twice, and a terminal fed duplicate output shows duplicated lines.
//
// Writes only to the model, never to the session's client log: these bytes are history that clients
// either already saw or will receive as part of a restored screen. Appending them would replay old
// output to an attached client as though it were new.
//
// term may be nil, in which case only rp is filled. What the trackers derive needs no emulator, and a
// session's state column should not depend on whether this build has one.
func (m *Manager) replayShimHistory(
	ctx context.Context, rec store.Session, fromSeq seq.Shim, term Terminal, rp *replayed,
) error {
	conn, shim, err := dialShim(rec.ShimSocket)
	if err != nil {
		return err
	}
	defer conn.Close()

	st, err := shim.State(ctx, &shimv1.StateRequest{})
	if err != nil {
		return fmt.Errorf("reading shim state: %w", err)
	}
	// Before anything is fed, and before the return below: a mode set before the oldest retained byte is set
	// by nothing else, whether the replay runs or the pump is the first to feed the model.
	if term != nil {
		rp.modes = adoptModes(m.log, rec, term, seq.Shim(st.OldestSeq))
	}
	if seq.Shim(st.OldestSeq) >= fromSeq {
		// Nothing retained before where the pump will start, so there is no history to replay.
		return nil
	}

	// Bounded, so a shim that keeps producing cannot make this loop run forever: only the bytes that
	// existed before the pump's starting point are wanted.
	replayCtx, cancel := context.WithTimeout(ctx, replayTimeout)
	defer cancel()

	sub, err := shim.Subscribe(replayCtx, &shimv1.SubscribeRequest{FromSeq: st.OldestSeq})
	if err != nil {
		return fmt.Errorf("subscribing for history: %w", err)
	}

	// One scanner across the whole replay, because a transmission's payload is chunked and it reassembles
	// across calls. A scanner per chunk would see fragments and record nothing.
	var replayScanner graphics.Scanner

	// Where the replay got to, so an end that is not the normal one can say how much of the screen was
	// rebuilt. The normal ends are the two breaks below, which reach fromSeq.
	replayedTo := seq.Shim(st.OldestSeq)

	for {
		out, err := sub.Recv()
		if err != nil {
			// Reaching the end of what is retained is the normal exit, not a failure: whatever was
			// written before this point is what the screen is rebuilt from.
			//
			// Logged when the stream ended early, because the consequence is a screen restored from part of
			// its history and nothing else says so. ttrpc closes a stream whose consumer has not drained
			// within a second, and this consumer feeds an emulator, so a slow enough replay truncates the
			// screen it was rebuilding. Same for the replay timeout.
			if replayedTo < fromSeq {
				m.log.Warn("the replay of a shim's history ended early, so the restored screen is partial",
					"session", rec.ID, "replayed_to", uint64(replayedTo), "wanted", uint64(fromSeq),
					"error", err)
			}
			break
		}
		data := out.Data
		// Trim the tail that the pump will deliver, so the boundary byte is written exactly once.
		chunkStart := seq.Shim(out.Seq)
		if end := chunkStart + seq.Shim(len(data)); end > fromSeq {
			if chunkStart >= fromSeq {
				break
			}
			data = data[:fromSeq-chunkStart]
		}
		// Recorded into cm's own image store as well as fed to the model, and the second half is not
		// optional. The model regains its images from this replay, but libghostty's formatter does not
		// re-emit them, so what a client actually receives on attach comes from this store. Without it a
		// client attaching after a restart got a screen of placements with nothing to resolve, and the image
		// was blank.
		//
		// Bookkeeping only: the segments are not re-emitted anywhere, so a transfer resolved here goes into
		// the store and nothing else. That is why this uses recordGraphics rather than handleGraphics, which
		// also builds the byte stream for clients.
		if rp.gfx != nil {
			for _, seg := range replayScanner.Scan(data) {
				if !seg.Graphics {
					continue
				}
				resolved, err := graphics.ReadTransfer(seg.Cmd)
				if err != nil {
					// A file-backed transfer whose file has gone since. Nothing to record, and nothing to
					// report either: the image was already on the model's screen or it was not.
					continue
				}
				recordGraphics(rp.gfx, resolved)
			}
		}
		// Fed the same bytes the pump would have, in the same order and before the graphics handling and
		// the prompt rewrite, so the markers are read exactly as the shell wrote them. See feedTerminal,
		// which does this for live output; this is the same two lines against history.
		rp.commands.Feed(data)
		rp.reports.Feed(data)
		rp.statuses.Feed(data)
		// The same application the pump makes, nesting aside: a replay cannot tell which of these bytes
		// came from a nested child, and the live session would have dropped those. The cost is a child's
		// report standing in the parent until the parent's next prompt or report replaces it.
		legacy, hasLegacy := rp.reports.Take()
		var lp *osc.Report
		if hasLegacy {
			lp = &legacy
		}
		events := rp.statuses.Take()
		for _, e := range events {
			rp.sawStatus = rp.sawStatus || !e.Prompt
		}
		rp.sawStatus = rp.sawStatus || hasLegacy
		applyStatusChunk(&rp.records, lp, events, time.Now())
		if term != nil {
			if err := term.Write(data); err != nil {
				return fmt.Errorf("replaying output: %w", err)
			}
			// At the chunk's own position, as the pump records them, so a mode the replay sets keeps where
			// it was set rather than where this server started.
			if rp.modes != nil && rp.modeWatch.MayChange(data) {
				if values, err := term.Modes(); err == nil {
					rp.modes.Observe(values, chunkStart)
				}
			}
		}
		replayedTo = chunkStart + seq.Shim(len(data))
		if replayedTo >= fromSeq {
			break
		}
	}

	// Discard anything the emulator generated in response: those answer queries from a program that
	// asked before this server existed, and nothing is waiting for the replies.
	if term != nil {
		term.TakePending()
	}
	return nil
}

func (m *Manager) buildTerminal(rows, cols uint16) (Terminal, error) {
	if m.newTerminal == nil {
		return nil, nil
	}
	if rows == 0 || cols == 0 {
		rows, cols = 24, 80
	}
	return m.newTerminal(rows, cols)
}

// persistMetadata writes title and directory changes to the store until the session ends.
func (m *Manager) persistMetadata(sess *Session) {
	sub := sess.subscribeMetadata()
	defer sess.unsubscribeMetadata(sub)

	for {
		select {
		case meta := <-sub.ch:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			upd := store.Update{Title: &meta.Title}
			// Only record a directory that exists on this machine. A session that has ssh'd
			// elsewhere reports a remote path, and storing it would send a new window somewhere
			// that does not exist locally.
			if meta.Cwd.IsLocal && meta.Cwd.Path != "" {
				upd.Cwd = &meta.Cwd.Path
			}
			// Written on every publish rather than only when it changed, which costs nothing: the row is
			// already being updated, and the report carries its own timestamp, so re-writing the same
			// values cannot make it look fresher than it is.
			//
			// This is the only copy. A report from `cm report` arrives as an RPC and never touches the
			// output stream, so unlike everything else in this struct it cannot be replayed from the
			// shim's log. See store.Session.Reported.
			upd.Reported = &store.ReportedState{
				State:  meta.Reported.State,
				Detail: meta.Reported.Detail,
				Source: meta.Reported.Source,
				At:     meta.Reported.At,
			}
			if err := m.store.Apply(ctx, sess.id, upd); err != nil {
				// Advisory, so the session continues. Logged because a `list` showing a stale
				// directory is otherwise unexplainable.
				m.log.Warn("recording session metadata failed",
					"session", sess.id, "error", err)
			}
			cancel()
		case <-sess.Done():
			return
		}
	}
}

// watch records a session's outcome once it ends and drops it from the registry.
func (m *Manager) watch(sess *Session) {
	<-sess.Done()
	// Once the outcome is recorded and the registry no longer holds the session. See Session.retired.
	if sess.retired != nil {
		defer close(sess.retired)
	}

	// A session this server deliberately let go of is still alive; its record must stay
	// as-is so the next server adopts it.
	if sess.Releasing() {
		m.mu.Lock()
		if m.sessions[sess.id] == sess {
			delete(m.sessions, sess.id)
		}
		m.mu.Unlock()
		return
	}

	_, code := sess.Ended()

	// Deliberately no "has this been replaced" check here.
	//
	// One was added and removed: guarding the write on `m.sessions[name] == sess` looked like protection
	// against an older incarnation clobbering a newer row, and it silently broke every detached session.
	// A session whose last client has gone is removed from the registry, so `cm run -d` reaches here with
	// no entry under its name, the check called that "replaced", and the outcome was never written --
	// leaving `cm status` reporting a finished session as running while `cm list` showed exited. The
	// registry answers "is this session being proxied now", not "is this the current session for this
	// name", and only the delete below may use it.
	//
	// The clobbering it was meant to prevent was never the real cause of what prompted it either: that was
	// a replacement shim unable to claim the socket while the old one still held it. That incident is why
	// the upgradable-shims entry in docs/ideas.md rules out fd-passing between two processes and re-execs
	// a single one instead.

	state := store.StateExited
	if code < 0 {
		// Genuinely unknown: the shim could not obtain a status at all, so there is nothing to report.
		//
		// Only that. A shell killed by a signal used to arrive here too, because Go's ExitCode returns -1
		// for "terminated by a signal" as well as for "has not exited", so a tracked session killed by
		// SIGTERM was recorded as a lost one with exit code 0 and `cm ls` reported success for it. The shim
		// now reports 128+signal, the shell convention, so a negative code means only what this branch
		// says.
		state = store.StateDead
		code = 0
	}
	// Ended by `cm shelve`, which writes the same state and code once the shell has gone. Both writers
	// say the same thing, so neither order can leave the record saying exited or dead. The code is zeroed
	// because it is the hangup's, which describes nothing about the session. See Manager.Shelve.
	if sess.shelving.Load() {
		state, code = store.StateShelved, 0
	}

	// An interactive session whose shell exited is finished business, so its record goes now rather than
	// waiting out the forget interval.
	//
	// The distinction is between a session a person was sitting in and one whose result nobody has
	// collected yet. Typing `exit` in a window means the output was already on screen and the person left;
	// there is no status left to report and nothing anyone asked to keep, so a record that lingers is a
	// placeholder holding an exit code nobody will read. Under the previous behavior every closed window
	// left one in `cm list` for five minutes, and with one session per window they accumulated visibly.
	//
	// zmx draws the same line, which is what prompted this: `zmx a foo` then `exit` removes the session at
	// once, while a detached `zmx run -d` that finishes keeps its record with `ended=` and `exit_code=`.
	// Measured both ways rather than assumed.
	//
	// The two kinds are told apart by whether anything ever attached and whether the output was being
	// saved. A `cm run` task sets CaptureOutput so its output outlives it, and a caller reads its status
	// from the record afterwards, so those are kept for the forget interval as before. Same for a session
	// asked to persist, and for one that ended without a client ever attaching, where the record is the
	// only evidence it ran at all.
	//
	// EverWatched rather than the current client count, and rather than any attachment: a client detaching
	// as its shell exits is exactly the shape of typing `exit`, so the count is already zero by the time
	// this runs, and `cm run` and `--no-attach` both attach briefly just to create the session.
	// keepRecord is checked first: `cm kill --keep` exists to leave something to look at afterwards, and
	// this rule would delete it a moment later.
	if state == store.StateExited && !sess.keepRecord.Load() && sess.EverWatched() &&
		!sess.record.PersistRequested && sess.record.LogPath == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := m.store.Delete(ctx, sess.id); err != nil {
			// Not fatal: the record simply expires on the usual schedule instead, which is the behavior
			// this replaces.
			m.log.Warn("forgetting an exited interactive session failed",
				"session", sess.id, "error", err)
		} else {
			m.releaseNames(ctx, sess.id)
			m.log.Info("forgot exited interactive session",
				"session", sess.id, "exit_code", code)
		}

		m.mu.Lock()
		if m.sessions[sess.id] == sess {
			delete(m.sessions, sess.id)
		}
		m.mu.Unlock()
		return
	}

	shimSeq, clientSeq := sess.resumePoints()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.store.Apply(ctx, sess.id, store.Update{
		State:     &state,
		ExitCode:  &code,
		LastSeq:   &shimSeq,
		ClientSeq: &clientSeq,
	}); err != nil {
		// A record that is already gone is the expected outcome of a kill, not a failure.
		//
		// Kill deletes the row and then this runs when the pump notices the shell exited, so the two
		// race by design and the delete usually wins. Logged as an error, it made `cm doctor` report an
		// error on every healthy `cm kill` -- which is worse than saying nothing, because a diagnostic
		// that cries wolf teaches people to ignore it.
		//
		// Anything else still matters: without the write, the next server sees a session as running and
		// tries to adopt a shim that is gone.
		if errors.Is(err, store.ErrNotFound) {
			m.log.Debug("session record was already removed when its outcome was recorded",
				"session", sess.id, "state", state)
		} else {
			m.log.Error("recording session outcome failed",
				"session", sess.id, "state", state, "error", err)
		}
	}
	m.log.Info("session ended", "session", sess.id, "state", state, "exit_code", code)

	m.mu.Lock()
	if m.sessions[sess.id] == sess {
		delete(m.sessions, sess.id)
	}
	m.mu.Unlock()
}

// OpenOptions describes an attach request that may need to create the session.
type OpenOptions struct {
	// Ref is what the caller asked for: a name, an "@id" reference, or empty for a session with no
	// name at all. Resolving it is Open's first job.
	//
	// Empty used to mean "allocate a name like s17". It now means what it says: a session identified
	// only by its ID, since an implicit name was never anything but a stand-in for an identity.
	Ref string
	// Rows and Cols size a newly created session.
	Rows, Cols uint16
	// XPixel and YPixel size a newly created session in pixels, zero when the client did not report
	// them. Passed to the shim so a program that reads the pty's pixel dimensions before doing anything
	// else, such as `kitten icat`, sees them in a session that has never been resized.
	XPixel, YPixel uint16
	// Command overrides the user's shell for a new session.
	Command []string
	// Dir is the working directory for a new session.
	Dir string
	// DirExplicit says Dir was asked for, with --dir, rather than filled in from the client's own working
	// directory. Only a revive reads it: an ended session that saved output comes back where it was unless
	// the caller named somewhere else. See prepareRestore.
	DirExplicit bool
	// Env holds extra KEY=VALUE entries for a new session.
	Env []string
	// Persist requests that this session's content survive a reboot, regardless of whether its
	// name matches the configured patterns.
	Persist bool
	// CaptureOutput saves this session's output so it can be read after the session ends, without
	// asking for reboot survival.
	//
	// Separate from Persist because the two differ in lifetime rather than mechanism. `cm run` sets
	// this so `cm history` works once the command exits, which is what it documents, but such a
	// session is finished business in seconds and must not sit in `cm list` for the week a
	// deliberately persisted session is kept.
	CaptureOutput bool
	// OnRestore overrides the configured restore behavior for this session. Empty means the
	// configured default.
	OnRestore RestoreAction
	// InShell runs Command by typing it into the user's shell once it prompts, rather than in place of the
	// shell.
	//
	// For a window that should outlive its command, which is kitty's launch --hold. The alternative,
	// `sh -c '"$@"; exec $SHELL -l' sh gr`, starts the program before any shell exists, so no preexec hook
	// runs: cm never hears the command start, `cm list` shows nothing running, and `cm doctor` reported the
	// session as having no shell integration. Typed, the shell runs it as if the user had, so its
	// integration reports it, the title hook fires, and quitting the program leaves that same shell at a
	// prompt. The same thing kitty's cmd_at_shell_startup does, and what a revive already does for a
	// declared resume command.
	InShell bool
	// typeOnStart is a declared resume command to type into the new shell once it prompts, set when a
	// revive restores one. See restoreDeclared.
	typeOnStart *typedCommand
	// Tags are the caller's own labels for a newly created session. Ignored when the session
	// already exists, since an attach is not how tags are changed.
	Tags map[string]string
	// Space is the space a newly created session is put in, as the caller asked for it. Ignored when the
	// session is running, since an attach is not how a session moves. Empty: a revive keeps its record's
	// space, and anything else takes InheritSpace.
	Space string
	// InheritSpace is the space of the session the client is inside, used when Space is empty and there is
	// no record to keep one from, so a session started from inside a space stays in it. Empty means default.
	InheritSpace string

	// restoreFrom is a saved log to replay before the session starts producing output. Set
	// internally when reviving a dead session, never by a caller.
	restoreFrom string
	// id is the identity allocated for a session being created. Set by Open, never by a caller.
	id string
	// name is Ref once it is known to be a name rather than an ID reference, so it can be bound to the
	// new session and matched against the persistence patterns. Empty for a session with no name.
	name string
	// notices are lines a new session's shim writes to its terminal before the command starts, so they sit
	// above the first prompt in every client and in the saved log. See startDir.
	notices []string
	// ClientEnv holds terminal-related variables from the attaching client, recorded so a shell
	// in the session can refresh them later.
	ClientEnv map[string]string
	// SSHAgent is the agent socket the creating client offers, a path on this machine, so a session this
	// creates has its agent link in place before its shell starts. See prepareAgent.
	SSHAgent string
	// Forwards are the other sockets the creating client forwards, by variable, as paths on this machine
	// already checked by usableForwards. See prepareForwards.
	Forwards map[string]string
	// IfRunning decides what a command does when the session is already running. Without a command it has
	// no effect, since attaching drops nothing. See refuseRunning.
	IfRunning IfRunning
	// ReadOnly marks a caller that only observes: `cm read --follow`, `cm attach --read-only`, and the
	// follower half of `cm send --follow`.
	//
	// It exists here for one decision, that such a caller must not revive a dead session. See
	// openExisting. Everything else read-only implies is a property of the attachment rather than of
	// opening the session, and lives on the token instead.
	ReadOnly bool
}

// EndedSessionError reports that a read-only caller asked for a session whose shell is gone.
//
// Carries what the reply needs rather than only saying so, because the caller is Attach and the answer it
// has to send is an Opened followed by an Exited: a follower is told the same thing whether the shell
// exited while it was watching or before it arrived. Without the fields it would have to re-read the
// record it was just refused on.
//
// Reports as ErrSessionGone so existing checks keep working.
type EndedSessionError struct {
	ID       string
	Label    string
	ExitCode int
	LastSeq  seq.Shim
}

func (e *EndedSessionError) Error() string {
	return fmt.Sprintf("%s: %s", e.ID, ErrSessionGone)
}

func (e *EndedSessionError) Is(target error) bool { return target == ErrSessionGone }

// Open returns the session a reference names, creating one when a name holds nothing yet.
//
// This is where a name being a binding rather than an identity pays for itself. Attaching, creating, and
// reviving are all the same operation now: resolve the reference, and if it resolves to nothing at all,
// allocate an identity and point the name at it. What used to be three code paths keyed on whether a
// record existed and what state it was in is one path with one decision in it.
func (m *Manager) Open(ctx context.Context, opts OpenOptions) (*Session, bool, error) {
	if opts.Ref == "" {
		// No name asked for, so none is bound. The session is reachable by ID, which is what makes
		// this safe: a session with no names is still addressable rather than stranded.
		return m.createWithID(ctx, opts)
	}

	value, isID := paths.SessionRef(opts.Ref)
	if isID {
		if err := paths.ValidateSessionID(value); err != nil {
			return nil, false, err
		}
		// An ID that names no record at all is a stale reference, and openExisting reports it as such.
		// Deliberately not created: an ID is allocated by cm rather than chosen, so a caller holding one
		// cm has never issued is holding something from a database that is gone, and inventing a session
		// for it would put them somewhere they did not ask to be.
		return m.openExisting(ctx, opts, value)
	}

	if err := paths.ValidateSessionName(value); err != nil {
		return nil, false, err
	}
	opts.name = value

	binding, err := m.store.Binding(ctx, value)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// A name pointing to another host is held, by a session there. Creating one here would take the
		// window off the session its name follows.
		if err := m.remoteNameError(ctx, value); err != nil {
			return nil, false, err
		}
		// A name nothing holds: allocate an identity and point the name at it. The name owns the
		// session it was created with, so killing by that name kills the session, which is what
		// `cm kill work` has always meant.
		return m.createAndBind(ctx, opts, store.KillTarget)
	case err != nil:
		return nil, false, err
	}

	sess, created, err := m.openExisting(ctx, opts, binding.SessionID)
	if errors.Is(err, store.ErrNotFound) {
		// A name pointing at a record that is not there at all. Nothing removes a record without its
		// names, so this should not happen, and refusing would leave the name permanently unusable while
		// looking like the session it named is merely missing. Healed by creating one and moving the name,
		// and logged rather than done quietly, since the state itself is a bug somewhere.
		m.log.Warn("name pointed at a session with no record; creating a new one",
			"name", value, "missing_session", binding.SessionID)
		return m.createAndBind(ctx, opts, binding.OnKill)
	}
	return sess, created, err
}

// refuseRunning reports whether an Open must be refused because its session is already running.
//
// Only for a caller that asked, and only when it carried a command: the command is what an attach to a
// running session drops, and dropping it silently is what this exists to stop. `cm attach work -- make` on
// a running session attached, exited 0, and never ran make. A session whose shell has exited is not
// running, and an Open with a command still revives it and runs the command.
func refuseRunning(opts OpenOptions, sess *Session) error {
	if opts.IfRunning != IfRunningError || len(opts.Command) == 0 {
		return nil
	}
	if ended, _ := sess.Ended(); ended {
		return nil
	}
	return &RunningSessionError{Ref: opts.Ref}
}

// openExisting returns the session with this ID, reviving it when its shell is gone.
//
// Reviving keeps the ID rather than allocating a new one, which is the point: an ID is the handle cm
// hands out and it has to stay usable, so `cm attach @a7k2m9x4` works on a session whose shell exited for
// the same reason attaching by name does. The alternative was tried first and it forced attach-by-ID to
// refuse outright, since it would have had to return a session whose ID was not the one asked for.
//
// What an ID promises is that it is never handed to a session that is not the continuation of the one it
// named. A revive satisfies that: same record, same content replayed from the same log, a new shell. The
// stronger reading -- that an ID names one shell and never a second -- bought nothing and cost the ability
// to attach by ID at all. It also leaked: a new ID meant a new log path, so the old log was orphaned with
// its record deleted, and expiry removes a log through the record that names it.
//
// Returns ErrNotFound when no record exists, and does not create. The caller decides what that means,
// because the two references differ: a name that resolves to nothing is healed by creating a session,
// while an ID that resolves to nothing is stale.
func (m *Manager) openExisting(
	ctx context.Context, opts OpenOptions, id string,
) (*Session, bool, error) {
	// Live in this server's registry is the common case, and by far the cheapest.
	m.mu.Lock()
	sess, ok := m.sessions[id]
	m.mu.Unlock()
	if ok {
		if err := refuseRunning(opts, sess); err != nil {
			return nil, false, err
		}
		sess.setLabel(opts.name)
		return sess, false, nil
	}

	rec, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, false, err
	}

	if rec.State == store.StateRunning {
		// Recorded as running but not in our registry, which happens if Reconcile could not adopt it.
		// Try once more before giving up: only ENOENT is conclusive, and a shim that was merely busy is
		// still holding a live shell.
		if alive, _ := probeShim(ctx, rec.ShimSocket); alive {
			sess, err := m.adopt(ctx, rec, rec.LastSeq, rec.ClientSeq, persistedRestore{})
			if err == nil {
				// Registered before the refusal rather than after: the adoption is worth keeping whatever
				// this caller wanted, since the shell it found is alive and was missing from the registry.
				m.mu.Lock()
				m.sessions[rec.ID] = sess
				m.mu.Unlock()
				if err := refuseRunning(opts, sess); err != nil {
					return nil, false, err
				}
				sess.setLabel(opts.name)
				return sess, false, nil
			}
		}
	}

	// An observer is told the session ended rather than being given a new shell.
	//
	// The revive below is deliberate for an interactive attach, and wrong for a reader. `cm read --follow`
	// on a session whose shell had exited started a fresh shell under it and then streamed that, so a read
	// command silently resurrected the thing it was asked to report on, and never returned: the session it
	// was following was alive again by its own doing, so no exit was ever coming. It hung until --timeout,
	// and without one it hung forever.
	//
	// Reported as ErrSessionGone, which the Attach handler already turns into Opened followed by Exited,
	// because that is the same answer a follower gets when the shell exits while it is watching. One
	// answer for one situation, whichever side of the attach the exit fell on.
	if opts.ReadOnly {
		return nil, false, &EndedSessionError{
			ID:       rec.ID,
			Label:    opts.name,
			ExitCode: rec.ExitCode,
			LastSeq:  seq.Shim(rec.LastSeq),
		}
	}
	if err := refuseShelved(opts, rec); err != nil {
		return nil, false, err
	}

	// Nothing to attach to, so a new shell starts under this ID with the old one's content replayed.
	//
	// Destructive and once silent: attaching to a session whose shell had exited started a fresh shell
	// under it, and the exit status and pid that were the only evidence the previous run happened went
	// with the deleted row. Logged rather than refused, because refusing would break the case this path
	// exists for: a terminal emulator restoring a saved window attaches by name and must get a working
	// session whether or not the previous one is still alive. What it must not do is pretend nothing was
	// there.
	opts = m.restoreOptions(opts, rec)
	m.log.Info("replacing an ended session with a new shell",
		"session", rec.ID, "name", opts.name, "previous_state", rec.State,
		"previous_exit_code", rec.ExitCode, "previous_shell_pid", rec.ShellPID,
		"content_restored", opts.restoreFrom != "")
	if err := m.store.Delete(ctx, rec.ID); err != nil {
		return nil, false, fmt.Errorf("replacing stale record for %s: %w", rec.ID, err)
	}

	// The same ID, so the socket and the log keep their paths. The wait for the previous shim's socket
	// in create is what makes that safe, and this is the case it was written for.
	opts.id = rec.ID
	sess, err = m.create(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	sess.setLabel(opts.name)
	return sess, true, nil
}

// createAndBind allocates an identity, creates the session, and points a name at it.
func (m *Manager) createAndBind(
	ctx context.Context, opts OpenOptions, onKill store.KillAction,
) (*Session, bool, error) {
	sess, created, err := m.createWithID(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	sess.setLabel(opts.name)
	if err := m.store.Bind(ctx, store.Binding{
		Name:      opts.name,
		SessionID: sess.id,
		OnKill:    onKill,
	}); err != nil {
		return nil, false, fmt.Errorf("binding %s to %s: %w", opts.name, sess.id, err)
	}
	m.log.Info("bound a new name", "name", opts.name, "session", sess.id, "on_kill", onKill)
	return sess, created, nil
}

// createWithID allocates an identity and creates the session under it.
func (m *Manager) createWithID(ctx context.Context, opts OpenOptions) (*Session, bool, error) {
	id, err := m.store.NewID(ctx)
	if err != nil {
		return nil, false, err
	}
	opts.id = id
	sess, err := m.create(ctx, opts)
	if err != nil {
		return nil, false, err
	}
	return sess, true, nil
}

// space is the space a session created from these options goes in: the one asked for, else the parent's,
// else default. A revive has already put its record's in Space by now; see inheritForRestore.
func (o OpenOptions) space() string {
	return cmp.Or(o.Space, o.InheritSpace, spaces.Default)
}

// inheritForRestore carries a dead session's saved state into the options that will recreate it.
//
// The record is deleted immediately after, so anything a restore needs has to be read here.
// Deliberately does not override what the caller asked for: an explicit directory or command on the
// new attach wins, because the user asking for something specific outranks what a previous
// incarnation happened to be doing.
//
// A kept session's own retention, Session.ExpireAfter, is deliberately not carried over. It described the
// ended session, kept so it could be revived, and this is the revive: a session that ends again later
// follows the configured schedule unless it is kept with a retention of its own again.
func (m *Manager) inheritForRestore(opts OpenOptions, rec store.Session) OpenOptions {
	// The session's own on_restore, kept from the attach that created or last revived it, unless this
	// revive names one. Set on opts, so it picks the restore behavior below and the new record keeps it.
	// Before it was kept, a session created with --on-restore=command came back as a shell after a reboot,
	// since only the reviving request's value was seen and a terminal restoring a window passes none. What it
	// lets run without the allowlist is narrower than what the request's own would: see restoreWhatRan.
	asked := opts.OnRestore
	if opts.OnRestore == "" {
		opts.OnRestore = RestoreAction(rec.OnRestore)
	}
	// Tags next, and deliberately not gated on persistence below. The record is about to be deleted
	// whether or not it had a log, so a session whose shell exited and is attached to again would
	// otherwise silently lose its tags, and it would lose them on a plain install where persistence
	// is off entirely. Tags describe the session rather than its content, so they survive on their
	// own terms.
	//
	// Merged with the caller's, with the record winning per key: the caller's only fill in what the record
	// lacks. --tag is documented as ignored when reattaching, and a revive is a reattach to a session whose
	// shell happens to have exited. The caller winning let a terminal restoring a window relabel the session
	// with a guess: kitty's wrapper tagged restored hubble-timescape windows worktree=filtering from whichever
	// kitty session had focus, the revive after a reboot took it, and `kspaces remove` of that worktree then
	// killed sessions whose windows were still open. `cm tag` is how a session is retagged.
	if len(rec.Tags) > 0 {
		merged := make(map[string]string, len(rec.Tags)+len(opts.Tags))
		for k, v := range opts.Tags {
			merged[k] = v
		}
		for k, v := range rec.Tags {
			merged[k] = v
		}
		opts.Tags = merged
	}

	// The space, for the reason tags are kept above: it says where the session is found, not what it held.
	// A revive is the session coming back, so it comes back where it was left, whatever --space says: the
	// same guess moved those sessions into gr. `cm space move` is how a session moves, ended ones included.
	// A record from before spaces has none, and then the caller's applies.
	if rec.Space != "" {
		opts.Space = rec.Space
	}

	if m.persist == nil || rec.LogPath == "" {
		return opts
	}

	// The replay path needs the log, and it only exists for a session that was persisting.
	opts.restoreFrom = rec.LogPath
	opts.Persist = true

	if opts.Dir == "" && rec.Cwd != "" {
		opts.Dir = rec.Cwd
	}

	action := opts.OnRestore
	if action == "" {
		action = m.persist.OnRestore
	}
	if action == "" {
		action = RestoreShell
	}

	if len(opts.Command) == 0 && action != RestoreNone {
		opts = m.restoreWhatRan(opts, rec, action, asked)
	}
	if action == RestoreNone {
		// Nothing is started. The client still gets the replayed screen, so the session reads as
		// history rather than as something running.
		opts.Command = []string{holdCommand}
	}

	return opts
}

// holdCommand is what a session runs when its restore behavior is "none".
//
// A process that waits rather than no process at all, because the rest of cm assumes a session has
// a pty and a child: without one there is nothing to attach to, resize, or read from. Reading from
// an empty stdin blocks until the session is killed, which is the desired "nothing is running"
// behavior with none of the special cases.
const holdCommand = "cat"

// create spawns a shim and records the session.
func (m *Manager) create(ctx context.Context, opts OpenOptions) (*Session, error) {
	if opts.Rows == 0 || opts.Cols == 0 {
		opts.Rows, opts.Cols = 24, 80
	}
	// Taken out of Command before anything records it, so the session runs and records the user's shell. A
	// revive then restores a shell rather than re-running the program in place of one.
	typed := opts.typeOnStart
	if opts.InShell && len(opts.Command) > 0 {
		typed = &typedCommand{argv: opts.Command, run: true, granted: true}
		opts.Command = nil
	}

	dir, notice, err := startDir(opts.Dir, m.home, runsCommand(opts.Command, typed))
	if err != nil {
		return nil, err
	}
	opts.Dir = dir
	if notice != "" {
		m.log.Info("session directory does not exist", "session", opts.id, "notice", notice)
		opts.notices = append(opts.notices, notice)
	}

	socket := m.dirs.ShimSocket(opts.id)
	if err := paths.CheckSocketPath(socket); err != nil {
		return nil, err
	}

	// Wait for a previous shim on this socket to go before spawning one that has to bind it.
	//
	// A shim stays reachable briefly after its shell exits, deliberately: it is the only thing that knows
	// the exit status, so it lingers for exitGrace to be asked. Reviving a session under the same ID inside
	// that window meant the new shim found the socket taken and died with "already served by a live shim",
	// while waitForShim below dialed the *old* shim, got an answer, and reported the new one ready.
	// The record was then left reading the previous incarnation's exit status with shell_pid 0, and nothing
	// was running.
	//
	// Reached by attaching to a session whose shell has exited, which is what a terminal emulator does when
	// it restores a saved window. Measured with `cm run --session r -- sh -c 'exit 7'` followed by
	// `cm attach --no-attach r`.
	//
	// Waiting here rather than loosening the shim's socket check, which refuses to unlink a socket that
	// something answers on for a good reason: removing a live shim's socket orphans it with no way back.
	if err := waitForSocketFree(ctx, socket, shimReleaseTimeout); err != nil {
		return nil, fmt.Errorf("waiting for the previous shim for %s to exit: %w", opts.id, err)
	}

	// Either reason produces a log; only the first makes the session long-lived.
	// Matched against the name rather than the ID, since a pattern like "kitty.*" is about what a
	// session is called. A session with no name is only persisted when it is asked for explicitly,
	// which is the honest reading: there is nothing for a pattern to match.
	requested := m.persistsSession(opts.name, opts.Persist)
	persisting := requested || opts.CaptureOutput

	logPath := ""
	if persisting {
		logPath = m.dirs.SessionLogDir(opts.id)
		opts.restoreFrom = m.migrateLegacyLog(opts.id, opts.restoreFrom, logPath)
	}

	rec := store.Session{
		ID:         opts.id,
		ShimSocket: socket,
		LogPath:    logPath,
		State:      store.StateRunning,
		Command:    slices.Clone(opts.Command),
		Cwd:        opts.Dir,
		Rows:       int(opts.Rows),
		Cols:       int(opts.Cols),
		Env:        opts.ClientEnv,
		Tags:       opts.Tags,
		Space:      opts.space(),
		// Records why there is a log, which is what expiry keys off.
		PersistRequested: requested,
		// What a revive of this session does, when the revive does not say. See inheritForRestore.
		OnRestore: string(opts.OnRestore),
	}
	// The session's own on_restore covers what this attach started. That is the spawn argv unless a command is
	// typed into the shell, by --in-shell or by a revive allowed to run it, and then it is that command,
	// bound to whichever frame opens next, its own. See keptGrantCovers.
	if opts.OnRestore != "" && typed != nil && typed.granted {
		rec.OnRestoreFrame = resumeNextFrame
	}
	// Carried into the new incarnation, bound to whichever frame opens next: the typed command's. See
	// resumeNextFrame.
	if opts.typeOnStart != nil && opts.typeOnStart.declared {
		rec.Resume = store.ResumeCommand{Argv: opts.typeOnStart.argv, Frame: resumeNextFrame}
	}
	// Record before spawning so a shim can never exist without a row describing it. A row
	// with no shim is recoverable; a shim with no row is invisible.
	if err := m.store.Create(ctx, rec); err != nil {
		return nil, err
	}

	// The previous run's end, read before the spawn: from here on the new shim appends to the same log.
	restore := persistedRestore{path: opts.restoreFrom}
	if restore.path != "" {
		limits := seqlog.FileLimits{}
		if m.persist != nil {
			limits = m.persist.Limits
		}
		end, err := persistedEnd(restore.path, limits)
		if err != nil {
			// Not fatal: a session without its old content still works. Without a bound the seed cannot
			// tell the two runs apart, so it is skipped rather than allowed to replay the new output twice.
			m.log.Warn("reading where the previous run ended failed, not restoring its content",
				"session", opts.id, "path", restore.path, "error", err)
			restore = persistedRestore{}
		} else {
			restore.until = end
		}
	}

	// An agent from the first prompt, for a shell that would otherwise have none, and the same for each
	// forward.
	agentLink := m.prepareAgent(&opts)
	forwardLinks := m.prepareForwards(&opts)

	// A command to bring back goes to the shell in its environment as well, for cm's integration to start
	// itself, and is typed in only if the shell does not take it. Command is empty here, so this is always the
	// default shell. See restoreEnv.
	if typed != nil {
		opts.Env = slices.Concat(opts.Env, restoreEnv(*typed, opts.Command))
	}
	pid, err := m.spawnShim(ctx, opts, socket, logPath)
	if err != nil {
		_ = m.store.Delete(ctx, opts.id)
		return nil, err
	}
	rec.ShimPID = pid
	if err := m.store.Apply(ctx, opts.id, store.Update{ShimPID: &pid}); err != nil {
		return nil, err
	}

	sess, err := m.adopt(ctx, rec, 0, 0, restore)
	if err != nil {
		_ = m.store.Delete(ctx, opts.id)
		return nil, err
	}
	if agentLink != "" {
		sess.setAgentLink(agentLink, opts.SSHAgent)
	}
	for variable, link := range forwardLinks {
		sess.setLink(variable, link, opts.Forwards[variable])
	}
	if typed != nil {
		go m.typeCommand(sess, *typed)
	}

	// Record the shell's pid for reporting. Inline first, so a listing run immediately after this shows
	// it, and retried in the background when that fails.
	//
	// Retried rather than left alone, which is what it did: this is one RPC to a shim that has just
	// started, nothing else ever writes the field, and `cm list` reads it straight from the record. So a
	// single transient failure meant a healthy session reported pid 0 for the rest of its life. It
	// surfaced as an e2e test waiting for a live pid and timing out with no other symptom, under two test
	// suites running at once, which is the sort of load that makes one RPC to a starting process fail.
	if !m.recordShellPID(ctx, sess) {
		go m.retryShellPID(sess)
	}

	// Logged with the name as well as the ID, and this is the line that ties the two together: every
	// other line about this session carries only the ID, which is stable, so a reader looking for
	// "what was work" needs one place that says.
	m.log.Info("created session",
		"session", opts.id, "name", opts.name, "shim_pid", pid, "persisting", persisting,
		"rows", opts.Rows, "cols", opts.Cols)

	m.mu.Lock()
	m.sessions[opts.id] = sess
	m.mu.Unlock()
	return sess, nil
}

// agentLink is the agent socket for a session, or empty when the path would not fit a unix socket. See
// internal/sshagent.
func (m *Manager) agentLink(id string) string {
	link := m.dirs.AgentSocket(id)
	if paths.CheckSocketPath(link) != nil {
		return ""
	}
	return link
}

// prepareAgent gives a session being created an agent socket of cm's, when its environment names no agent
// of its own, and points it at the creating client's agent before the shell starts. Returns the link, or
// empty when the session does not use one.
//
// A shell with no SSH_AUTH_SOCK is a session created from another machine: sessionenv.CrossHost sends no
// sockets, and a server keeps none of its own. Its shell then started with no agent at all, so `git push`
// in it failed with "Permission denied (publickey)" from every laptop, forwarding or not. A local session
// keeps the agent it inherited, which is what it had before.
//
// Pointed before the spawn, because a shell's startup files decide on an agent once. A link that led
// nowhere at the first prompt would have been replaced by whatever fallback they chose.
func (m *Manager) prepareAgent(opts *OpenOptions) string {
	for _, kv := range opts.Env {
		if strings.HasPrefix(kv, sshagent.EnvVar+"=") {
			return ""
		}
	}
	link := m.agentLink(opts.id)
	if link == "" {
		return ""
	}
	if err := sshagent.Point(link, opts.SSHAgent); err != nil {
		// The session still works without an agent, as every remote one did before this.
		m.log.Warn("preparing the session's agent socket failed", "session", opts.id, "error", err)
		return ""
	}
	opts.Env = append(slices.Clone(opts.Env), sshagent.EnvVar+"="+link)
	return link
}

// forwardLink is the link for a session's forwarded variable, or empty when the path would not fit a unix
// socket.
func (m *Manager) forwardLink(id, variable string) string {
	link := m.dirs.ForwardSocket(id, variable)
	if paths.CheckSocketPath(link) != nil {
		return ""
	}
	return link
}

// prepareForwards is prepareAgent for the other sockets the creating client forwards: each gets a link
// pointed before the shell starts and named by its variable in the shell's environment. A variable the
// environment already sets is left alone. A forward the client does not offer is not set at all, rather
// than set to a link that leads nowhere: fnox, the first user, then fails every forwarded secret instead
// of resolving it locally. Returns the links made, by variable.
func (m *Manager) prepareForwards(opts *OpenOptions) map[string]string {
	if len(opts.Forwards) == 0 {
		return nil
	}
	set := make(map[string]bool, len(opts.Env))
	for _, kv := range opts.Env {
		if name, _, ok := strings.Cut(kv, "="); ok {
			set[name] = true
		}
	}
	var links map[string]string
	env := slices.Clone(opts.Env)
	for _, variable := range slices.Sorted(maps.Keys(opts.Forwards)) {
		if set[variable] {
			continue
		}
		link := m.forwardLink(opts.id, variable)
		if link == "" {
			continue
		}
		if err := sshagent.Point(link, opts.Forwards[variable]); err != nil {
			m.log.Warn("preparing a session's forwarded socket failed",
				"session", opts.id, "variable", variable, "error", err)
			continue
		}
		if links == nil {
			links = make(map[string]string, len(opts.Forwards))
		}
		links[variable] = link
		env = append(env, variable+"="+link)
	}
	opts.Env = env
	return links
}

// sweepAgentLinks removes the agent and forward links of sessions this server does not hold, which a
// server that stopped uncleanly leaves behind. Called once adoption has finished, since a session revived
// later points its own links again.
func (m *Manager) sweepAgentLinks() {
	agents, err := filepath.Glob(filepath.Join(m.dirs.Runtime, paths.AgentSocketPrefix+"*"+paths.AgentSocketSuffix))
	if err != nil {
		return
	}
	forwards, err := filepath.Glob(filepath.Join(m.dirs.Runtime, paths.ForwardSocketPrefix+"*"+paths.AgentSocketSuffix))
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, path := range slices.Concat(agents, forwards) {
		name := filepath.Base(path)
		var id string
		if rest, ok := strings.CutPrefix(name, paths.ForwardSocketPrefix); ok {
			id, _, _ = strings.Cut(rest, "-")
		} else {
			id = strings.TrimSuffix(strings.TrimPrefix(name, paths.AgentSocketPrefix), paths.AgentSocketSuffix)
		}
		if _, live := m.sessions[id]; live {
			continue
		}
		if err := os.Remove(path); err != nil {
			m.log.Warn("removing a stale agent socket failed", "path", path, "error", err)
		}
	}
}

// shellPIDAttempts and shellPIDRetryDelay bound the retry above.
//
// Bounded rather than indefinite: a shim that cannot answer after this is not going to, and a goroutine
// polling one forever would outlive every reason to care. Five seconds in total, which is generous against
// what it is waiting for, since the shim answered a readiness dial before this ran.
const (
	shellPIDAttempts   = 10
	shellPIDRetryDelay = 500 * time.Millisecond
)

// recordShellPID asks a session's shim for its shell's pid and stores it, reporting whether it landed.
func (m *Manager) recordShellPID(ctx context.Context, sess *Session) bool {
	st, err := sess.State(ctx)
	if err != nil {
		m.log.Warn("reading shim state failed", "session", sess.id, "error", err)
		return false
	}
	if st.ShellPid <= 0 {
		// A shim that reports no shell has nothing to record yet. Not an error: it answers before its
		// shell is necessarily up.
		return false
	}
	shellPID := int(st.ShellPid)
	if err := m.store.Apply(ctx, sess.id, store.Update{ShellPID: &shellPID}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// The record is gone, so the session has been removed and there is nothing left to describe.
			// Treated as done rather than retried, or the retry would run until it gave up on every
			// short-lived session.
			return true
		}
		m.log.Warn("recording shell pid failed", "session", sess.id, "error", err)
		return false
	}
	return true
}

// retryShellPID keeps trying to record the shell pid until it lands, the session ends, or it gives up.
func (m *Manager) retryShellPID(sess *Session) {
	for range shellPIDAttempts {
		select {
		case <-sess.Done():
			return
		case <-time.After(shellPIDRetryDelay):
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ok := m.recordShellPID(ctx, sess)
		cancel()
		if ok {
			return
		}
	}
	// Said out loud, because the visible result is a session listed with pid 0 and nothing else to explain
	// it, which is the state this retry exists to avoid.
	m.log.Warn("gave up recording the shell pid; this session will report pid 0", "session", sess.id)
}

// shimArgs builds the argv a shim is spawned with.
//
// Separated from spawnShim so what is passed can be asserted without spawning a process. That matters
// because the failure mode here is silent: a field that OpenOptions carries and this function forgets
// produces a working session with one thing missing, which is how a client's pixel size reached the
// server and never reached the pty. `kitten icat` then refused to draw anything, and the error it
// printed named the terminal rather than cm.
func (m *Manager) shimArgs(opts OpenOptions, logPath string) []string {
	args := []string{
		"--runtime-dir", m.dirs.Runtime,
		"--state-dir", m.dirs.State,
		"shim",
		"--session", opts.id,
		// Spelled out rather than left for the shim to derive, because only this side knows the value
		// above is an identity. A shim that added the sigil itself exported `@name` under an older server.
		"--session-ref", paths.FormatSessionID(opts.id),
		"--rows", strconv.Itoa(int(opts.Rows)),
		"--cols", strconv.Itoa(int(opts.Cols)),
	}
	// Only when known. A client that reported no pixel size must leave the pty's fields zero, since
	// that is how a program tells that the terminal cannot report them.
	if opts.XPixel > 0 && opts.YPixel > 0 {
		args = append(args,
			"--xpixel", strconv.Itoa(int(opts.XPixel)),
			"--ypixel", strconv.Itoa(int(opts.YPixel)),
		)
	}
	if logPath != "" {
		args = append(args, "--persist-dir", logPath)
		if m.persist != nil {
			if m.persist.Limits.MaxLines > 0 {
				args = append(args, "--persist-max-lines", strconv.Itoa(m.persist.Limits.MaxLines))
			}
			if m.persist.Limits.MaxBytes > 0 {
				args = append(args, "--persist-max-bytes",
					strconv.FormatInt(m.persist.Limits.MaxBytes, 10))
			}
		}
	}
	// A session asked for no directory, as one a client on another machine creates, whose own directory
	// means nothing here, starts in the home directory rather than inheriting the server's: a server
	// started from ~/projects/cm put every such session there.
	if dir := cmp.Or(opts.Dir, m.home); dir != "" {
		args = append(args, "--dir", dir)
	}
	// Absent means nothing to say, which is what an older server meant by leaving it out.
	if len(opts.notices) > 0 {
		args = append(args, "--notice", strings.Join(opts.notices, "\n"))
	}
	if len(opts.Command) > 0 {
		args = append(args, "--")
		args = append(args, opts.Command...)
	}
	return args
}

// DirMissingError refuses a command whose working directory does not exist.
type DirMissingError struct {
	Dir string
}

func (e *DirMissingError) Error() string {
	return fmt.Sprintf("directory %s does not exist, so the command was not run", e.Dir)
}

// runsCommand reports whether a new session runs something other than a shell or the hold that stands in for
// one: a command in place of the shell, or one typed into it.
func runsCommand(command []string, typed *typedCommand) bool {
	if typed != nil {
		return true
	}
	return len(command) > 0 && !slices.Equal(command, []string{holdCommand})
}

// startDir decides where a new session starts when dir, the directory it asked for, may not exist: dir when
// it does, home with a line saying so when only a shell is starting, and a refusal when a command is.
//
// A missing directory failed the shim's chdir before it bound its socket, so every such Open waited the full
// ten-second readiness timeout and then reported only that the shim did not become ready. Reached when a
// remote host is recreated: kspaces passes the project's directory on that host, which is gone until the
// repository is cloned again, so a window started again there never got a shell.
//
// A shell is moved rather than refused, since a prompt somewhere else is still a usable window and the
// line above it says where it is. A command is refused, since `make` or `rm -rf build` run from the home
// directory does something nobody asked for.
func startDir(dir, home string, command bool) (string, string, error) {
	if dir == "" {
		return dir, "", nil
	}
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		return dir, "", nil
	}
	if command {
		return "", "", &DirMissingError{Dir: dir}
	}
	fallback := home
	if fi, err := os.Stat(home); home == "" || err != nil || !fi.IsDir() {
		fallback = "/"
	}
	return fallback, fmt.Sprintf("cm: %s does not exist; starting in %s", dir, fallback), nil
}

// spawnShim re-execs this binary as a shim and waits for its socket.
//
// Go cannot fork, so re-exec replaces the double-fork a C implementation would use. The
// child is deliberately not waited on: it must outlive this server, so it is reparented to
// init by letting this process release it. Setsid detaches it from the server's session so
// a signal sent to the server's process group cannot reach it.
func (m *Manager) spawnShim(ctx context.Context, opts OpenOptions, socket, logPath string) (int, error) {
	args := m.shimArgs(opts, logPath)

	cmd := exec.Command(m.selfExe, args...)
	cmd.Env = append(withoutRestoreEnv(os.Environ()), opts.Env...)
	cmd.SysProcAttr = newShimSysProcAttr()
	// The shim's own stdio is not a terminal and must not be the server's: inheriting it
	// would tie the shim's lifetime to the server's console.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil

	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("spawning shim for %s: %w", opts.id, err)
	}
	pid := cmd.Process.Pid

	// Release the child rather than waiting: it outlives this server by design. Without
	// this the process would remain a zombie until the server exits.
	go func() { _ = cmd.Wait() }()

	if err := waitForShim(ctx, socket); err != nil {
		return pid, fmt.Errorf("shim for %s did not become ready: %w", opts.id, err)
	}
	return pid, nil
}

// waitForShim polls until the shim's socket accepts a connection.
//
// Polling rather than a readiness handshake keeps the shim simpler, and the socket
// appearing is exactly the condition that matters: the shim binds before spawning the
// shell, so a connectable socket means the session is usable.
func waitForShim(ctx context.Context, socket string) error {
	deadline := time.Now().Add(shimReadyTimeout)
	for {
		if conn, err := net.Dial("unix", socket); err == nil {
			conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s", shimReadyTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// shimReleaseTimeout bounds how long to wait for a previous shim to release its socket.
//
// Longer than the shim's own exitGrace, which is how long it stays reachable after its shell exits: this
// has to outlast that or it would give up while the old shim was still doing what it is supposed to.
const shimReleaseTimeout = 5 * time.Second

// waitForSocketFree blocks until nothing answers on a socket path.
//
// The inverse of waitForShim, and needed for the same reason that one exists: a socket path is the only
// name a shim has, so two incarnations of a session cannot overlap on it. Dialing rather than checking
// whether the file exists, because a stale file nothing answers on is exactly the case that must not wait
// -- the shim removes such a file itself when it binds.
func waitForSocketFree(ctx context.Context, socket string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	// Tracks how long the path has been refusing connections without interruption. A stale socket
	// refuses forever, a busy listener recovers within a few milliseconds, and the errno is identical,
	// so elapsed refusal is the only thing that separates them.
	refusingSince := time.Time{}

	for {
		conn, err := net.Dial("unix", socket)
		switch {
		case err == nil:
			conn.Close()
			refusingSince = time.Time{}

		case socketAbsent(err):
			// Conclusive: nothing can be listening on a path that does not exist or is not a socket.
			return nil

		default:
			// A refusal, which a live shim with a full accept queue and a socket left behind by a
			// crashed one both produce. Returning here is what the bug was: it let a replacement shim
			// try to bind a path a live shim still held, which fails with an error naming the socket
			// rather than the cause. Surfaced as TestWaitForSocketFreeWaitsForALiveListenerToClose
			// failing under a parallel `go test ./...`.
			//
			// Waiting forever is not right either, since a stale socket must not stall every create
			// for the whole timeout. So a sustained refusal is taken as absence.
			if refusingSince.IsZero() {
				refusingSince = time.Now()
			}
			if time.Since(refusingSince) >= socketRefusalGrace {
				return nil
			}
		}

		if time.Now().After(deadline) {
			// Reported rather than spawning anyway, because spawning would fail with a socket error that
			// says nothing about the cause. A shim that will not exit is a real problem and this names it.
			return fmt.Errorf("still answering after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Get returns a live session by name.
func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[id]
	return sess, ok
}

// List returns session records, with live details filled in from the registry.
func (m *Manager) List(ctx context.Context) ([]store.Session, error) {
	records, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range records {
		if sess, ok := m.sessions[records[i].ID]; ok {
			records[i].LastSeq, records[i].ClientSeq = sess.resumePoints()
		}
	}
	return records, nil
}

// SetTags changes a session's tags, returning the resulting set.
//
// The read and the write are not in one transaction, so two callers editing the same session at the
// same time can lose one edit. Accepted rather than solved: tags are edited by hand or by a script
// that knows what it wants, the store serializes writes to a single connection anyway, and a
// compare-and-swap would push a version number into an API where nothing else needs one. What is
// avoided is worse: applying set and remove as separate writes, which would leave a session
// half-retagged if the second failed.
func (m *Manager) SetTags(
	ctx context.Context, id string, set map[string]string, remove []string, replace bool,
) (map[string]string, error) {
	rec, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// Non-nil even when the result is empty, since that is what tells the store to clear the column
	// rather than leave it alone.
	next := map[string]string{}
	if !replace {
		for k, v := range rec.Tags {
			next[k] = v
		}
	}
	for k, v := range set {
		next[k] = v
	}
	// After set, so removing and setting the same key in one call removes it. Either order is
	// defensible; this one is chosen because remove is the more specific instruction.
	for _, k := range remove {
		delete(next, k)
	}

	if err := m.store.Apply(ctx, id, store.Update{Tags: next}); err != nil {
		return nil, err
	}
	m.log.Info("tagged session", "session", id, "tags", tags.Format(next))

	if len(next) == 0 {
		// Reported the way the store reads it back, so a caller sees the same thing whether it
		// checks the response or lists afterwards.
		return nil, nil
	}
	return next, nil
}

// Clients reports how many clients are attached to a session.
func (m *Manager) Clients(id string) int64 {
	m.mu.Lock()
	sess, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return 0
	}
	return sess.Clients()
}

// forget drops everything cm holds about a session: its persisted output, its names, and its record.
//
// One function because the three have to go together, and they did not. Kill deleted the row and left
// the log file, and `ExpireDeadSessions` is the only other thing that removes a log: it walks records,
// so once the row was gone nothing could ever collect the file. Measured on a real install before this
// existed, 149 logs in the state dir with 118 of them belonging to no session, 85 MB that nothing would
// ever free. The symptom is a state directory that only grows, which points nowhere near `cm kill`.
//
// logPath is passed rather than read from the store, because the caller that matters holds a live
// session and its record rather than a row.
func (m *Manager) forget(ctx context.Context, id, logPath string) error {
	if logPath != "" {
		// A log that cannot be removed is not a reason to keep the record, matching ExpireDeadSessions:
		// the row is what makes a session visible, and a stranded file is the smaller problem.
		if err := removeSessionLog(logPath); err != nil && !os.IsNotExist(err) {
			m.log.Warn("removing the log of a forgotten session failed",
				"session", id, "path", logPath, "error", err)
		}
	}
	m.releaseNames(ctx, id)
	return m.store.Delete(ctx, id)
}

// removeSessionLog deletes a persisted log in whichever layout it has.
func removeSessionLog(path string) error {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return seqlog.RemoveDir(path)
	}
	return os.Remove(path)
}

// migrateLegacyLog moves a single-file log an older shim wrote into the segmented layout the new shim
// will continue, and returns what to restore from.
//
// Without it a session revived after upgrading restores once from the old file and then persists only
// what follows, so the next reboot loses everything from before the upgrade. A failure keeps the old
// file to restore from, which costs that history later rather than the screen now.
func (m *Manager) migrateLegacyLog(id, restoreFrom, dir string) string {
	if restoreFrom == "" || restoreFrom == dir {
		return restoreFrom
	}
	info, err := os.Stat(restoreFrom)
	if err != nil || info.IsDir() {
		return restoreFrom
	}
	if err := seqlog.MigrateFile(restoreFrom, dir); err != nil {
		m.log.Warn("moving a persisted log to segments failed, restoring from the old file",
			"session", id, "path", restoreFrom, "error", err)
		return restoreFrom
	}
	return dir
}

// KillOptions says how a session should be stopped and what to do with what it leaves behind.
//
// A struct rather than three parameters, because two of them are booleans: `Kill(ctx, id, false, 9)`
// does not say which of force and keep the false belongs to, and a reader has to count.
type KillOptions struct {
	// Force is maximally forceful: SIGKILL, and forget the session even if its shim cannot be reached.
	Force bool
	// Signal ends the session with something other than the default. Zero means SIGHUP, or SIGKILL
	// with Force.
	Signal int32
	// Keep retains the record, the names and the saved output after the shell is stopped, leaving the
	// session listed as ended rather than gone. See KillRequest.keep for why the default is the
	// opposite.
	Keep bool
	// ExpireAfter is the kept session's own retention, replacing the configured schedule for its record
	// once it has ended. Zero leaves the schedule in charge. Only meaningful with Keep, and the service
	// refuses it without, since a record that is forgotten now has nothing left to expire.
	ExpireAfter store.Expiry
}

// Kill terminates a session, and forgets it unless asked to keep it.
//
// Without force, an unreachable shim is left recorded rather than forgotten: it may be
// busy rather than dead, and forgetting it would orphan a live shell. force exists for the
// case where the user knows better.
func (m *Manager) Kill(
	ctx context.Context, id string, opts KillOptions,
) (surviving []int32, err error) {
	force, sig := opts.Force, opts.Signal
	m.mu.Lock()
	sess, live := m.sessions[id]
	m.mu.Unlock()

	// Logged because this function used to log nothing at all, and it deletes the session record.
	//
	// That combination made a killed session indistinguishable from one killed from outside cm. All that
	// was left afterwards was the shim's "shim exiting" with exit_code=-1, which names neither the signal
	// nor who sent it, so after losing real work there was nothing to read. The shim logs its side too;
	// this is the side that knows a *request* arrived and what asked for it.
	m.log.Info("killing session",
		"session", id, "force", force, "signal", sig, "keep", opts.Keep,
		"expire_after", opts.ExpireAfter.String(), "live", live)

	if live {
		// Set before the shell is stopped, because watch() runs as soon as it dies and would otherwise
		// forget the record for being an interactive session that ended -- the rule that keeps a closed
		// window from leaving a row behind, and exactly the wrong one here. The same flag holds the
		// declared resume command still, since the hangup closes the program's frame before the shell
		// dies, and that close would otherwise withdraw it.
		if opts.Keep {
			sess.keepRecord.Store(true)
		}
		// A session whose shell has already exited is not a failure to stop, whatever the RPC says.
		//
		// This window is narrow and real: the shell exits, the shim starts shutting down and closes its
		// connection, and the session is still in the registry. Shutdown then fails with a transport error,
		// and reporting that would be wrong twice over. The caller asked for the session to be gone and it
		// is, and returning early left the record in the database forever, since the delete below never ran.
		//
		// Found as a flaky `cm kill --all` reporting "stopping d5: ttrpc: closed" under -race, which widens
		// the window enough to hit. Checked after the call rather than before, because before is its own
		// race: the shell can exit between the check and the RPC.
		left, err := sess.Shutdown(ctx, force, sig)
		if err != nil && !force {
			// Two ways to recognize a session that has already gone, because they can arrive in either
			// order and only one of them is a state the server has caught up with.
			//
			// Ended() alone is not enough: the server learns of an exit by watching the output stream, so a
			// shim whose connection has already closed can report a transport error while this session
			// still looks alive. That surfaced as a flaky `cm kill --all` reporting "stopping s14: ttrpc:
			// closed" from a test that creates twenty rapidly-exiting sessions, which hits the window often
			// enough to fail a run in three. The resize path above already checks both for the same reason.
			ended, _ := sess.Ended()
			if !ended && !isSessionOver(err) && !isTransportClosed(err) && !isProcessGone(err) {
				// The shell is still running, so it is not being ended and nothing about it is frozen: a
				// program that later quits on its own withdraws its declaration as usual.
				sess.keepRecord.Store(false)
				return nil, fmt.Errorf("stopping %s: %w", id, err)
			}
		}
		surviving = left
		// Give the shim a moment to exit so its socket is gone before returning, which
		// lets the name be reused immediately.
		select {
		case <-sess.Done():
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
		if opts.Keep {
			// watch() records the state and the exit code, the same as for a shell that exited on its own,
			// so the retention is all there is to write here.
			return surviving, m.keepFor(ctx, id, opts.ExpireAfter)
		}
		return surviving, m.forget(ctx, id, sess.record.LogPath)
	}

	rec, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// Not in the registry: try the shim directly in case another server started it.
	if alive, _ := probeShim(ctx, rec.ShimSocket); alive {
		conn, shim, dialErr := dialShim(rec.ShimSocket)
		if dialErr == nil {
			defer conn.Close()
			resp, err := shim.Shutdown(ctx, &shimv1.ShutdownRequest{
				Force:  force,
				Signal: sig,
			})
			// A shim that answered the probe and then vanished is the outcome the caller wanted, not a
			// failure to stop it. This path has no Session to ask about liveness, so the error is the only
			// evidence available -- which is why the transport check matters more here than above.
			//
			// This is where the flaky `cm kill --all` came from. A test creating twenty rapidly-exiting
			// sessions reaches Kill after the session left the registry but while its shim is still
			// shutting down, so the probe succeeds and the request loses the race, and cleanup reported
			// "stopping d14: ttrpc: closed" about one run in three.
			if err != nil && !force && !isSessionOver(err) && !isTransportClosed(err) &&
				!isProcessGone(err) {
				return nil, fmt.Errorf("stopping %s: %w", id, err)
			}
			if resp != nil {
				surviving = resp.SurvivingPids
			}
			if opts.Keep {
				// No watch() on this path, since the session belongs to no registry here, so the state is
				// recorded from what is known: the shim answered and was asked to stop, and nothing will
				// ever learn its exit status. That is what dead means, as opposed to exited.
				state := store.StateDead
				update := store.Update{State: &state}
				if opts.ExpireAfter != 0 {
					update.ExpireAfter = &opts.ExpireAfter
				}
				if err := m.store.Apply(ctx, id, update); err != nil {
					return surviving, fmt.Errorf("recording %s as stopped: %w", id, err)
				}
				return surviving, nil
			}
			return surviving, m.forget(ctx, id, rec.LogPath)
		}
		if !force {
			return nil, fmt.Errorf("cannot reach shim for %s: %w", id, dialErr)
		}
	}

	if rec.State == store.StateRunning && !force {
		return nil, fmt.Errorf("shim for %s is unreachable; use --force to forget it", id)
	}
	if opts.Keep {
		// Nothing was stopped and nothing is being dropped, so the request is satisfied by recording the
		// retention, if one was asked for. Reachable only for a session already recorded as ended, since
		// force and keep cannot be combined and the branch above refuses a running one. A suspend reaches
		// it for a session whose shell had already exited, and dropping the retention there would leave
		// that session on the week's schedule it asked to be taken off.
		return nil, m.keepFor(ctx, id, opts.ExpireAfter)
	}
	return nil, m.forget(ctx, id, rec.LogPath)
}

// keepFor records a kept session's own retention. Zero writes nothing, leaving whatever the record already
// says: a second `cm kill --keep` without a retention is not a request to clear one.
func (m *Manager) keepFor(ctx context.Context, id string, e store.Expiry) error {
	if e == 0 {
		return nil
	}
	if err := m.store.Apply(ctx, id, store.Update{ExpireAfter: &e}); err != nil {
		return fmt.Errorf("recording how long to keep %s: %w", id, err)
	}
	return nil
}

// Forget drops the record, the names and the saved output of a session that has already ended.
//
// It refuses a session that is still alive, with no override, and that is the whole reason it is a
// separate call from Kill: the two answer different questions, and only one of them can refuse. Kill is
// asked to end a shell, so "it is still running" is not a reason to decline. Forget is asked to drop a
// record, and a live shell is exactly the reason to decline, since dropping it would leave a shim holding
// a pty that nothing can reach or name again.
//
// So there is no force here. `cm kill --force` is the escape hatch for a shim that cannot be reached: it
// says what it does, which is to stop trying and accept the orphan.
//
// Liveness is the registry plus the recorded state, and deliberately not a probe of the shim. A shim
// outlives its shell, so an exited session's socket answers for a while yet, and probing reported a `cm
// run` that had already finished with its status recorded as still running. The record is what says whether
// a session is over, which is the same reason ExpireDeadSessions does not re-probe. The registry covers the
// other half, a session this server is proxying whose record has not caught up.
//
// A row that says running with no shim behind it is therefore refused as well, and stays refused until a
// server start marks it dead. That is the conservative half of the same invariant: `ECONNREFUSED` from a
// shim means busy at least as often as it means gone, so treating unreachable as dead here would forget a
// live shell that was merely slow.
func (m *Manager) Forget(ctx context.Context, id string) error {
	m.mu.Lock()
	_, live := m.sessions[id]
	m.mu.Unlock()

	rec, err := m.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if live || rec.State == store.StateRunning {
		return fmt.Errorf("%s is still running; use `%s kill` to stop it first", id, paths.Name)
	}

	m.log.Info("forgetting session", "session", id, "state", rec.State)
	return m.forget(ctx, id, rec.LogPath)
}

// ExpireDeadSessions removes dead sessions older than the configured age, along with their logs.
//
// Necessary rather than tidy: without it both the session list and the disk grow forever across
// reboots, and a machine that opens a session per terminal window accumulates them quickly.
//
// Only sessions that are not running are considered, and liveness is not re-probed here: a session
// recorded as dead has already been probed by Reconcile, and probing again would let a slow shim be
// deleted for being busy.
//
// A record carrying a retention of its own, from `cm kill --keep --expire-after`, is measured against that
// instead of either configured interval, and one kept for never is skipped outright.
func (m *Manager) ExpireDeadSessions(ctx context.Context, now time.Time) (int, error) {
	if m.persist == nil || m.persist.ExpireAfter <= 0 {
		return 0, nil
	}

	records, err := m.store.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("listing sessions to expire: %w", err)
	}

	cutoff := now.Add(-m.persist.ExpireAfter)
	// A session that saved no output is forgotten far sooner. See ForgetUnpersistedAfter.
	unpersistedCutoff := cutoff
	if m.persist.ForgetUnpersistedAfter > 0 {
		unpersistedCutoff = now.Add(-m.persist.ForgetUnpersistedAfter)
	}

	removed := 0
	for _, rec := range records {
		if rec.State == store.StateRunning {
			continue
		}
		// A live session in the registry is never expired, whatever the record says: the record can
		// lag, and deleting a session someone is attached to would be worse than keeping a stale
		// row.
		if _, live := m.Get(rec.ID); live {
			continue
		}
		// UpdatedAt rather than CreatedAt: what matters is how long ago the session stopped being
		// useful, not how long ago it started.
		// Keyed on whether persistence was *asked for*, not on whether a log exists. `cm run` writes
		// a log so its output survives the command, and treating that as a deliberately persisted
		// session would put every command a user runs in `cm list` for a week.
		limit := cutoff
		if !rec.PersistRequested {
			limit = unpersistedCutoff
		}
		// A session's own retention outranks both, in either direction, since it is what `cm kill --keep
		// --expire-after` asked for this session in particular. Never is how a suspended session survives
		// past the week: only `cm forget` or `cm kill` removes it.
		switch {
		case rec.ExpireAfter.Never():
			continue
		case rec.ExpireAfter > 0:
			limit = now.Add(-time.Duration(rec.ExpireAfter))
		}
		if rec.UpdatedAt.After(limit) {
			continue
		}

		if err := m.forget(ctx, rec.ID, rec.LogPath); err != nil {
			return removed, fmt.Errorf("expiring session %s: %w", rec.ID, err)
		}
		removed++
		m.log.Info("expired dead session", "session", rec.ID, "age", now.Sub(rec.UpdatedAt),
			"expire_after", rec.ExpireAfter.String())
	}
	return removed, nil
}

// HistoryFromDisk renders a finished session's output by replaying its persisted log.
//
// Necessary because a session that ends leaves the registry, taking its terminal model with it, so
// there would otherwise be no way to read what a command printed once it exited. That is the common
// case for `cm run`, where the output is the whole point.
func (m *Manager) HistoryFromDisk(
	ctx context.Context, name string, format serverv1.HistoryFormat,
) ([]byte, error) {
	return m.replayFromDisk(ctx, name, func(term Terminal) ([]byte, error) {
		switch format {
		case serverv1.HistoryFormat_HISTORY_FORMAT_VT:
			return term.VT()
		case serverv1.HistoryFormat_HISTORY_FORMAT_HTML:
			return term.HTML()
		case serverv1.HistoryFormat_HISTORY_FORMAT_ANSI:
			return term.ANSI()
		default:
			return term.Plain()
		}
	})
}

// ReadFromDisk renders the tail of a finished session's persisted output.
//
// The same replay as HistoryFromDisk with a different render, which is the point of splitting them: a
// finished command's output is the common case for `cm read`, since `cm run` waits for the command and
// the session is already gone by the time anything reads it.
func (m *Manager) ReadFromDisk(
	ctx context.Context, name string, lines int, unwrap, raw bool,
) ([]byte, error) {
	return m.replayFromDisk(ctx, name, func(term Terminal) ([]byte, error) {
		if raw {
			// unwrap is not passed on: it describes a rendering, and raw output does not go through one.
			return term.TailVT(lines)
		}
		return term.Tail(lines, unwrap)
	})
}

// RenderSnapshot turns a slice of a live session's output into text.
//
// Replayed into a throwaway terminal rather than rendered from the session's own model, and that is the
// point rather than an implementation detail: the session's model holds the *current* screen, which is
// what attached clients are looking at, so writing historical bytes into it would corrupt their view.
// A fresh model also means the result describes only the bytes asked for, instead of whatever the
// screen happened to contain.
//
// raw returns the bytes as the program emitted them, skipping the model entirely. Nothing needs
// rendering in that case, and building a terminal to hand back its input would only risk changing it.
func (m *Manager) RenderSnapshot(
	data []byte, rows, cols uint16, unwrap, raw bool,
) ([]byte, error) {
	if raw {
		return data, nil
	}
	if len(data) == 0 {
		return nil, nil
	}
	if m.newTerminal == nil {
		// Consistent with the other read paths: without an emulator the bytes cannot be rendered, and
		// handing back raw output where plain text was asked for would be wrong rather than degraded.
		return nil, errors.New("terminal rendering is unavailable, so output cannot be rendered")
	}
	if rows == 0 || cols == 0 {
		rows, cols = 24, 80
	}

	term, err := m.newTerminal(rows, cols)
	if err != nil {
		return nil, err
	}
	defer term.Close()

	if err := term.Write(data); err != nil {
		return nil, fmt.Errorf("replaying output: %w", err)
	}
	// Discard anything the emulator generated in response: those answer queries from a program that is
	// not listening to this model.
	term.TakePending()

	// Everything the slice produced, with no line bound. The slice is already bounded by the command
	// boundary it started at, so a line count would be a second, unrelated limit -- which is why the
	// CLI refuses to combine them.
	return term.Tail(0, unwrap)
}

// replayFromDisk rebuilds a finished session's screen from its saved log and hands it to render.
//
// Necessary because a session that ends leaves the registry, taking its terminal model with it, so there
// would otherwise be no way to read what a command printed once it exited.
func (m *Manager) replayFromDisk(
	ctx context.Context, name string, render func(Terminal) ([]byte, error),
) ([]byte, error) {
	term, err := m.replayTerminal(ctx, name)
	if err != nil || term == nil {
		return nil, err
	}
	defer term.Close()
	return render(term)
}

// replayTerminal builds a throwaway terminal model holding a finished session's persisted output, which the
// caller closes. Nil with no error when the log is empty.
func (m *Manager) replayTerminal(ctx context.Context, name string) (Terminal, error) {
	rec, err := m.store.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	if rec.LogPath == "" {
		return nil, fmt.Errorf(
			"session %s has ended and was not persisting, so its output is gone", name)
	}

	limits := seqlog.FileLimits{}
	if m.persist != nil {
		limits = m.persist.Limits
	}

	f, err := seqlog.OpenPersisted[seq.Shim](rec.LogPath, limits)
	if err != nil {
		return nil, fmt.Errorf("opening persisted log for %s: %w", name, err)
	}
	defer f.Close()

	oldest, end := f.Bounds()
	if end == oldest {
		return nil, nil
	}
	data, _, err := f.ReadFrom(oldest)
	if err != nil {
		return nil, fmt.Errorf("reading persisted log for %s: %w", name, err)
	}

	if m.newTerminal == nil {
		// Without an emulator the bytes cannot be rendered. Returning them raw would be wrong for
		// plain text, which is what a caller piping this expects.
		return nil, fmt.Errorf("session %s has ended and terminal rendering is unavailable", name)
	}

	rows, cols := uint16(rec.Rows), uint16(rec.Cols)
	if rows == 0 || cols == 0 {
		rows, cols = 24, 80
	}
	term, err := m.newTerminal(rows, cols)
	if err != nil {
		return nil, err
	}
	if err := term.Write(data); err != nil {
		term.Close()
		return nil, fmt.Errorf("replaying output for %s: %w", name, err)
	}
	// Discard anything the emulator generated: those answer queries from a program that is gone.
	term.TakePending()
	return term, nil
}

// Close stops tracking sessions without terminating them.
//
// Shims are left running on purpose: that is what makes a server restart invisible to a
// running shell. The next server adopts them via Reconcile.
func (m *Manager) Close() error {
	m.cursors.closeAll()
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, sess := range m.sessions {
		sessions = append(sessions, sess)
	}
	m.sessions = make(map[string]*Session)
	m.mu.Unlock()

	// Every session is let go of before any position is read, and each pump has returned before its own is.
	//
	// The pump appends a chunk to the client log before it advances lastSeq, the window resumePoints
	// documents. Positions read while a pump is inside it count the chunk in the client position and not in
	// the shim one, so the next server resubscribes from before the chunk, receives it again, and appends it
	// to a log already numbered past it: the output shows twice, and a report in it counts as a new one, which
	// satisfies a `cm wait` issued after the restart. Done is closed on the pump's way out, so after it no
	// chunk is half processed.
	//
	// All released first, then all waited for, so the pumps wind down together rather than one after another.
	for _, sess := range sessions {
		sess.Close()
		fault.At(fault.AfterSessionRelease)
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	for _, sess := range sessions {
		select {
		case <-sess.Done():
		case <-waitCtx.Done():
			// Recorded anyway: a pair that may repeat one chunk is far better than none, which would make the
			// next server resubscribe from wherever the record last said.
			m.log.Warn("session output pump did not stop before shutdown; resume point may repeat output",
				"session", sess.id)
		}
	}

	// Its own deadline, so a slow pump cannot spend the time the writes need.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, sess := range sessions {
		// Persist both resume points so the next server picks up exactly here. The client position is
		// stored alongside the shim one because they count the same output differently and the adopting
		// server needs both: one to resubscribe with, one to number its client log from.
		shimSeq, clientSeq := sess.resumePoints()
		upd := store.Update{LastSeq: &shimSeq, ClientSeq: &clientSeq}
		// With the positions, so a clean restart has the modes as of the last chunk rather than as of the last
		// write persistModes made, up to modesWriteInterval earlier. Only for a session with a model, which
		// is the only kind that records them.
		if sess.hasModel() {
			modes := sess.Modes()
			upd.Modes = &modes
		}
		if err := m.store.Apply(ctx, sess.id, upd); err != nil {
			// Losing this means the next server resubscribes from an older position and replays
			// output the client already saw, so it is worth knowing about.
			m.log.Error("recording resume point failed",
				"session", sess.id, "seq", shimSeq, "error", err)
		}
	}
	return nil
}
