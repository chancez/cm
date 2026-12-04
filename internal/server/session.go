// Package server owns session bookkeeping and is the only entry point clients use.
//
// It sits between clients and shims: it spawns and adopts shims, proxies terminal bytes,
// and holds whatever terminal state is needed to bring a reattaching client up to date.
// Clients never talk to a shim directly, which keeps fanout and policy in one place and
// leaves shims ignorant.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chancez/cm/internal/ansi"
	"github.com/chancez/cm/internal/capability"
	"github.com/chancez/cm/internal/cmlog"
	"github.com/chancez/cm/internal/fault"
	"github.com/chancez/cm/internal/graphics"
	"github.com/chancez/cm/internal/input"
	"github.com/chancez/cm/internal/osc"
	"github.com/chancez/cm/internal/paths"
	"github.com/chancez/cm/internal/progstatus"
	"github.com/chancez/cm/internal/seq"
	"github.com/chancez/cm/internal/seqlog"
	"github.com/chancez/cm/internal/store"
	"github.com/chancez/cm/internal/termmodes"
	"github.com/chancez/cm/internal/transport"
	"github.com/chancez/cm/internal/vt"
	shimv1 "github.com/chancez/cm/proto/cm/shim/v1"
)

// ErrSessionGone reports that a session's shell has exited, so a client should stop rather
// than reconnect.
var ErrSessionGone = errors.New("session has ended")

// DefaultRecentBytes bounds the output the server retains per session.
//
// The server keeps a window of what it has consumed so a client attaching mid-session sees
// recent output rather than starting from a blank screen, and so a client that reconnects
// after a brief outage can resume from its own position. Once the terminal model lands, a
// fresh attach is served by replaying screen state instead, and this only has to cover the
// reconnect case.
//
// 16 MiB rather than the 1 MiB it was, and the reason is images rather than text. cm inlines a graphics
// transfer that named a file, so a command of a few dozen bytes becomes a payload the size of the
// image: `kitten icat` on a 565398 byte screenshot converts it to 1207200 bytes of RGB, which cm emits
// as 1609600 base64 characters in one append. seqlog truncates any single append past its bound to the
// bound's last bytes, so an append larger than the window is a *guaranteed* gap for every client, not a
// slow-client race: the front of the image is evicted before any client is even woken. The client then
// repaints, and a repaint erases what the image just drew. Measured in a real kitty as an image that
// appears and vanishes, every time, for any image over the old bound.
//
// The memory is not spent up front. seqlog grows its buffer on demand up to the bound, so a session that
// only ever prints text holds what it printed; a session that displays a screenshot holds one. 16 MiB
// covers a 2560x1440 RGB inline, which is 11059200 bytes of pixels and 14745600 of base64.
const DefaultRecentBytes = 16 << 20 // 16 MiB

// Session is one live session as the server sees it: a connection to its shim, the
// terminal state derived from its output, and the set of attached clients.
type Session struct {
	// id is the session's identity, and the key it is registered under. Fixed for its whole life.
	id string
	// label is what to call this session when talking to a person: a name bound to it, or its ID with
	// the sigil so the value can be typed straight back. Display only, and deliberately not identity:
	// a name can be pointed at another session at any time, so anything that looks a session up has to
	// use id or it will find the wrong one.
	label  string
	record store.Session

	// conn and shim reach the session's shim. The server is the shim's only client.
	//
	// The interface rather than the concrete client, since the only thing done with it is closing: that
	// is what keeps the transport swappable without every holder naming it.
	conn transport.Conn
	shim shimv1.ShimClient

	// capsMu guards what the shim reported it can do, and whether it has been asked.
	//
	// Its own mutex rather than mu, which already has a documented order against termMu. Nothing else
	// needs to be consistent with this: a shim is one process running one binary for its whole life, so
	// its capabilities are fixed from the moment it starts and cached rather than re-queried.
	capsMu    sync.Mutex
	shimCaps  capability.Set
	capsAsked bool
	// shimBuild is the version string this session's shim reports, cached beside the capabilities above
	// because it arrives in the same reply and cannot change for the life of the shim.
	//
	// Worth surfacing because a shim outlives the build that started it, so a session can be running code
	// several releases old while the server is current. `cm doctor` could say how many builds were in play
	// and not which session ran which, and that gap sent a real investigation looking at the wrong things.
	shimBuild string

	// term accumulates terminal state so a reattaching client can be restored. Nil until
	// the VT layer lands; the fanout below does not depend on it.
	//
	// The pointer is guarded by mu, since the pump clears it when the model fails. Feeding it and
	// reading a snapshot from it are serialized by termMu instead.
	term Terminal

	// termMu pairs the terminal model's contents with modelSeq below.
	//
	// Separate from mu because the pump no longer feeds the model before waking clients: output is
	// delivered first and the model catches up afterwards, so the model can lag the log. Anything
	// that serializes a screen must therefore learn how far that screen goes, and must not be able
	// to see one without the other.
	//
	// Lock order is mu then termMu, never the reverse, and nothing may acquire mu while holding
	// termMu. That is why feedTerminal releases mu before taking termMu, and why the calls that
	// publish metadata happen after termMu is dropped.
	termMu sync.Mutex
	// modelSeq is the log position just past the last bytes the terminal model has consumed.
	//
	// A position in the log's numbering, not the shim's, because it is what a fresh attach streams
	// from after replaying a screen. Streaming from the log's end instead would silently drop
	// everything the model had not caught up to yet, which is output the client would never see.
	modelSeq seq.Log
	// modelMoved is closed and cleared whenever the model advances or is discarded, so a caller that needs
	// the model to reach a position can wait for it. Guarded by termMu, and made on demand by
	// modelMovedLocked, since most sessions never have anything waiting.
	modelMoved chan struct{}
	// resumeOrders remembers a client's attach order by process id, so one that comes back after a dropped
	// stream keeps its place rather than becoming the newest attachment.
	//
	// It exists because a repaint is delivered as a gap, which makes the client drop its resume position and
	// reattach. That is a real attach with a new order, and ResizeFirstAttach and ResizeLastAttach both
	// decide who sizes the session from the order, so a repaint moved sizing between windows with nobody
	// having attached or detached on purpose. An outage reconnect did the same thing for the same reason.
	//
	// Keyed on the client's process id, which is already on the wire and is stable across a reconnect
	// because the client redials from inside the same process. Only recorded when a stream ends *without* a
	// deliberate detach: somebody who detaches on purpose has left, and should lose the earliest slot.
	//
	// It carries lastInputAt as well as the order, because the same entry holds both and both are lost the
	// same way. activeClientLocked names the window someone is using from lastInputAt, and that drives the
	// mark in `cm clients list`, `cm clients current`, and which window `cm clients upgrade --current` acts
	// on. A client that reattached had never typed as far as the server knew, so the mark moved to another
	// window: type in A, run vim in A, quit it, and the repaint hands the mark to B.
	//
	// An older client sends no pid, which reads as zero and is ignored, so it keeps the previous behaviour.
	//
	// A pid survives `cm clients upgrade` too, which is not obvious and was got wrong here first: the client
	// re-execs, and exec keeps the process id, which is the whole reason reexecForUpgrade uses it rather than
	// spawning a child. So an upgraded client is recognised by the same key as a reconnecting one. Measured on
	// a forced upgrade: the client came back with its order restored.
	//
	// What a pid does not survive is being reused by an unrelated process after this client exited. An entry
	// is consumed on first use and there are at most maxResumeOrders of them, so the window is small and the
	// consequence is only a place in the attach order. Not worth an identity of its own.
	resumeOrders map[int32]resumeState

	// outPartial holds the tail of a chunk that ends inside an unfinished escape sequence, and
	// outPartialSeq is that tail's position in the shim's numbering.
	//
	// The pump holds those bytes rather than passing them on, so every scanner downstream is looking at
	// whole sequences. Two of them were not, and each failed differently:
	//
	//   - RewritePromptRedraw skipped a prompt marker it received in pieces, so the client got redraw=1 and
	//     its terminal cleared the prompt on the next resize, waiting for a repaint that arrives in the
	//     pty's coordinates rather than the window's. The prompt is cleared and does not come back.
	//   - noteQueries did not record a terminal-only query it received in pieces. The stream is forwarded
	//     verbatim, so the client's terminal answered anyway and answerFromClient discarded the reply,
	//     nothing being outstanding to match it. The program that asked waits forever. Measured across
	//     seven query shapes, OSC 11 among them, which is the `wallfacer -h` hang the proxy exists for.
	//
	// Held before the graphics transform on purpose, so the bytes are still the shim's and lastSeq can
	// simply not count them. Holding after it would mean mapping post-transform lengths back to shim
	// positions, which is the two-numbering-spaces mistake in a new place.
	//
	// Owned by the pump goroutine alone, so no lock: every read and write is in processChunk.
	outPartial    []byte
	outPartialSeq seq.Shim

	// modeTracker and modeWatch follow the modes the program has set, for noteModes. Owned by the pump
	// goroutine alone, like outPartial. See internal/termmodes.
	modeTracker *termmodes.Tracker
	modeWatch   termmodes.Watch
	// modesChanged is signalled when modes changes, for persistModes. Buffered, depth one, as
	// restoreChanged is.
	modesChanged chan struct{}

	// recent holds output consumed from the shim, so clients can subscribe from a
	// position rather than only receiving what arrives after they connect. Using the same
	// log type as the shim means the gap semantics are identical on both hops.
	recent *seqlog.Log[seq.Log]

	mu sync.Mutex
	// lastSeq is one past the last sequence number consumed from the shim, and is the
	// resume point if this server restarts.
	lastSeq seq.Shim
	// modes is modeTracker's state as of the last chunk, for the store and for `cm info`.
	modes []termmodes.Mode
	// ended is set once the shim reports the shell exited.
	ended    bool
	exitCode int
	// title and cwd are what the shell last reported about itself, for clients and for
	// listing. cwdURI is the same directory as the shell sent it, keeping the host.
	title  string
	cwd    osc.Cwd
	cwdURI string
	// rawPwd is the last directory seen in the terminal model, which is what a change is measured
	// against. Kept so a repeat report can be recognized without re-parsing.
	//
	// Equal to cwdURI except while this session hosts a nested attach, when the model holds the
	// child's directory and cwd holds this session's own.
	rawPwd string
	// baseTitle is the last title seen in the terminal model, which is what a change is measured
	// against.
	//
	// Equal to title except while this session hosts a nested attach, when the model holds the
	// child's title and title deliberately holds this session's own. Separating them is what lets
	// the nesting end without the child's last title being mistaken for a change this session just
	// made. cwd needs no equivalent because rawPwd already plays this part for it.
	baseTitle string
	// command is what the shell last reported about itself via OSC 133: whether a command is running
	// and, when the shell says so, which one.
	//
	// Derived from the output stream rather than asked of the terminal model, because these are events
	// rather than state libghostty retains. A terminal has no "is a command running" to query.
	command osc.CommandState
	// baseCommand is the tracker's latest state, which a change is measured against.
	//
	// The counterpart of baseTitle, and separate from command for the same reason: while this session
	// hosts a nested attach the tracker follows the child's markers, and command must stay this
	// session's own. Comparing against the tracker alone would treat the child's last command as a
	// change to publish once the nesting ended.
	baseCommand osc.CommandState

	// records are the session's program status records, one per id a program reported on. reported
	// below is their summary. Guarded by mu.
	records progstatus.Records

	// reported is what a program inside the session said about itself, and takes precedence over
	// command above.
	//
	// Precedence, not merging: a program that says it is blocked knows something the shell cannot
	// express, since a shell reports a command as running whether it is computing or waiting at a prompt
	// of its own. Empty when nothing has reported, in which case the derived state stands.
	reported Reported
	// reportRuns counts how many times a report has changed the session's state.
	//
	// The counterpart of command.Runs, and needed for the same reason: a wait issued after sending input
	// has to tell "the state I am seeing describes my own work" from "it was already in that state". For
	// OSC 133 that question is answered by counting commands, and a session driven by reports alone never
	// increments it, so a `send --wait` against one could never observe a start and burned its whole
	// timeout on work that had already finished.
	reportRuns uint64

	// commands parses the OSC 133 markers out of the output stream.
	//
	// Outside mu deliberately: it is fed only by the pump, which is the single writer to terminal
	// state, so it needs no lock, and taking one per chunk of output would be on the hot path. The
	// state it produces is copied into command above, which is guarded.
	commands osc.CommandTracker

	// reports parses cm's own OSC sequence out of the output stream, which is how a shell integration
	// reports what OSC 133 cannot express.
	//
	// Outside mu for the same reason as commands, and fed from the same place. What it produces goes
	// into reported above, so a sequence and a `cm report` call end up in exactly the same field: the
	// sequence is a faster transport for the same statement, not a second kind of state.
	reports osc.ReportTracker

	// statuses parses program status reports (OSC 7501) out of the output stream, the protocol whose
	// records reported is now the summary of. Outside mu for the reason commands is.
	statuses osc.StatusTracker

	// boundaries records where each command's output begins, so a caller can read back the last N
	// commands instead of guessing with a line count.
	//
	// Guarded by boundariesMu rather than left unlocked like the two trackers above, and the difference
	// is not an inconsistency: those are written by the pump and read only through fields it copies
	// under mu, while this is read directly by whichever goroutine is serving a Read RPC. One writer
	// and many readers still needs a lock.
	//
	// Its own mutex rather than mu, because a read of the boundaries must not contend with the
	// metadata that every chunk of output touches.
	boundariesMu sync.Mutex
	boundaries   *osc.BoundaryTracker

	// gfxScan pulls kitty graphics commands out of the output stream.
	//
	// Outside mu for the same reason as commands and reports: only the pump feeds it. Unlike those two
	// it *removes* bytes from what clients see, which the two sequence-number spaces already allow,
	// since the prompt rewrite beside it lengthens the stream. What must not happen is the shim's
	// numbering being computed from the shortened bytes, and it is not: lastSeq comes from the pump's
	// `data`, which is out.Data minus only a held-back partial marker, both of which are shim bytes.
	gfxScan graphics.Scanner
	// gfxNextID numbers the images a program transmitted without naming, and gfxLoading says whether a
	// transmission is still arriving so its continuation chunks are not each given a name of their own.
	//
	// Both live on the pump's goroutine, like gfxScan and the OSC trackers beside it, so neither takes a
	// lock. Counted per session rather than globally: the ids only have to be unique within one terminal.
	gfxNextID  uint32
	gfxLoading bool
	// gfxCellHeight is the cell height in pixels the model was last resized with, kept so a restore can
	// crop an image that scrolled above the viewport: the offset is in pixels and the placement's row is
	// in cells. Guarded by mu, unlike the two above, because attach reads it and resize writes it.
	gfxCellHeight uint16
	// modelRows and modelCols are the size the model currently holds, tracked because the Terminal
	// interface has no getter and NoteCellSize has to change a model's cell scale without changing its
	// layout. Passing a client's own size there instead would reflow the session to whichever window
	// attached last, which is the surprise releaseClientSize exists to avoid. Guarded by mu.
	modelRows uint16
	modelCols uint16
	// gfxStore keeps the payloads those commands carried, so images can be re-sent on attach.
	//
	// Its own lock inside, because an attaching client reads it while the pump writes. Separate from
	// libghostty's image storage on purpose: that holds decoded pixels for rendering, this holds the
	// compressed bytes a program sent, and rebuilding a transmission from decoded pixels was measured
	// at 90x the inbound size.
	gfxStore *graphics.Store

	// log records what this session does. Never nil.
	log *slog.Logger

	// resizePolicy decides which client sets the size. Empty behaves as ResizeLeader.
	resizePolicy ResizePolicy
	// clients tracks each attached client's size, keyed by its attachment.
	clientSizes map[*attachToken]*clientSize
	// evicts holds each attachment's eviction channel, so `cm detach` can reach a client that is
	// blocked waiting for output. Keyed by the same token as clientSizes, and removed by detach.
	evicts map[*attachToken]chan struct{}
	// attachments holds each live attachment by its token, so one can be dropped by something other than
	// its own stream: see dropInstance. Added with the attachment and removed by detach.
	attachments map[*attachToken]attachment
	// upgrading marks the evictions that are upgrade requests rather than plain detaches, so the
	// streaming loop knows which kind of Detached to send.
	//
	// A side table rather than a field on the channel, because the channel is a bare signal and closing
	// it is the only thing that wakes a blocked client. Written before the close for that reason: the
	// reader wakes as soon as the channel closes, so a flag set afterwards would sometimes arrive too
	// late and the client would exit instead of coming back.
	upgrading map[*attachToken]bool
	// switching maps an eviction to the session reference the client should come back attached to, for
	// the evictions that are switches rather than upgrades.
	//
	// A reference rather than an ID because the caller decides which is right: an ordinary switch sends an
	// ID so the client lands on exactly that session, while a switch that rebound this window's name sends
	// the name, which can recreate the session if it has gone in the meantime where an ID would only
	// fail.
	switching map[*attachToken]string
	// queries holds each attachment's channel for questions cm needs that client to answer: the
	// background colour, the clipboard, the window's pixel size. Keyed like evicts, and removed by detach.
	//
	// A channel per client rather than the output log, because these bytes are addressed to one client
	// rather than to everything watching the session. Putting a question in the log would send it to every
	// attached terminal and each would answer, which is the duplicate-reply bug in a new costume, and it
	// would also record in the session's scrollback a question the shell never asked.
	//
	// Buffered, so the output pump is never blocked behind a slow client's socket. A full buffer drops the
	// question, which costs one unanswered query rather than a stalled session.
	queries map[*attachToken]chan []byte
	// requests is the ordered queue of outstanding proxied questions and replies waiting behind them.
	//
	// One queue per session rather than per client, because the ordering that must be preserved is the
	// *program's*: it asked its questions in an order down one pty and expects the answers in that order,
	// regardless of which client each question went to. See pendingRequest.
	requests []*pendingRequest
	// clock reads the current time, so a test can drive request expiry without sleeping. Nil means
	// time.Now.
	clock func() time.Time
	// leader is the attachment that last sent real typing, under ResizeLeader.
	leader *attachToken
	// links are this session's forwarded sockets by the variable that names each, SSH_AUTH_SOCK for its
	// agent. See syncLinks. linksMu serializes repointing them, outside mu since it is filesystem work.
	links   map[string]*socketLink
	linksMu sync.Mutex
	// forwardLink is where a link for a forwarded variable goes. See setForwardLinks.
	forwardLink func(variable string) string
	// attachOrder increases with each attach.
	attachOrder uint64
	// watched records that a client attached in order to display the session, as opposed to one that
	// attached only to create it or to stream its bytes. See EverWatched.
	watched bool

	// metaSubs are notified when the title or directory changes: the manager persists them, and
	// each attached client forwards them on so a terminal emulator can react. Keyed by pointer
	// so a client can remove its own.
	metaSubs map[*metaSub]struct{}

	// hostingSubs are notified when this session starts or stops hosting a nested attachment, so each
	// attached client can hand its detach key to the inner client and take it back afterwards. Keyed
	// by pointer, like metaSubs, so a client can remove its own.
	hostingSubs map[*hostingSub]struct{}

	// hosting counts the nested attachments running inside this session's shell, keyed by the
	// session each is attached to.
	//
	// While this is non-empty, nothing arriving in the output stream is a statement about *this*
	// session, and noteMetadata, noteCommand, and noteReport all decline to attribute it. The
	// reasoning is not about the bytes, which are indistinguishable, but about who can be speaking:
	// this session's shell is blocked inside `cm attach` for the whole time, so it reports nothing,
	// and every report on this pty therefore belongs to the child.
	//
	// A count per child rather than a bool, because attaching twice to the same session from inside
	// this one is legal, and the first of them detaching must not unfreeze a session the second is
	// still driving.
	hosting map[string]int

	// announced counts the clients that told this session's *pty* they were nested, rather than telling
	// the server, keyed by the nonce each announced itself with.
	//
	// Separate from hosting for two reasons. The key is a nonce rather than a session, since a session ID
	// from another host means nothing here, so it must not reach `cm list`'s hosting field. And what the
	// two authorize differs: see hostingStateLocked. A set rather than a count, because one client is one
	// nonce and a repeat of the same one is that client reconnecting after a server restart, not a second.
	//
	// Attribution is deliberately *not* suppressed for these, unlike hosting. The reasoning that justifies
	// suppressing it there does apply -- this shell is blocked in the ssh for the whole interval -- but the
	// derived values are the only thing a local consumer has for a session on another host: the OSC 7 that
	// arrives carries the remote host, and `cm_launch.py` reads exactly that to open a split there. Taking
	// it away would trade a fixed detach key for a broken split. See docs/ideas.md on a session's location.
	announced map[string]announcedClient

	// chunkSeq is the shim sequence number of the output chunk being processed, guarded by mu.
	//
	// Carried so a reply can be attributed to the chunk whose query produced it. In the shim's numbering,
	// because the shim is what consumes it.
	chunkSeq seq.Shim
	// chunkAt is when that chunk arrived from the shim, so a reply can report how long cm held it.
	//
	// The span this gives is the server's own share, shim-receipt to reply-handover, and it exists because
	// it is the only span that can be measured on a session whose shim predates the build. since_read in the
	// shim covers the whole round trip and is better, and it reaches nothing that is already running. The
	// reported `62;22c` was on such a session, which is why this is here.
	chunkAt time.Time
	// chunkOnAlt is whether the model was on the alternate screen when that chunk began.
	//
	// Recorded here rather than queried at reply time, and that is a constraint rather than a preference: the
	// model produces a reply synchronously inside term.Write, so writeReplies runs with termMu already held
	// and asking the model anything there deadlocks. It answers whether the asker was a full-screen program,
	// which for the reported case is the difference between nvim and a shell prompt hook.
	chunkOnAlt bool

	// frames is the stack of command frames the shells writing to this pty have opened, outermost first.
	//
	// One entry per command in flight, which for one shell is at most one; the depth comes from an ssh, where
	// the far side's shell writes its own frames through this same pty. That is what makes the stack a
	// location: the frames name, in order, what this session is currently inside.
	//
	// Bounded, because these arrive as ordinary output like everything else here. Past the bound a frame is
	// ignored rather than dropping the oldest, so the outermost frames -- the ones that say where the session
	// went -- survive a stream of junk.
	frames []sessionFrame

	// resume is the command a program in this session declared it should be restarted with, bound to the
	// frame it was declared in. See resume.go.
	resume store.ResumeCommand
	// typed is the command line the shell's outermost open frame is running, bound to that frame, which a
	// revive brings back when nothing was declared. See noteTypedLocked.
	typed store.TypedCommand
	// onRestoreFrame is what the session's own on_restore lets run without the allowlist, bound to a frame the
	// way a declaration is. See store.Session.OnRestoreFrame and bindGrantLocked.
	onRestoreFrame string
	// restoreChanged is signalled when resume, typed or onRestoreFrame changes, so the manager can write them
	// to the store off the pump.
	// Buffered with a depth of one and coalescing, like a metadata subscription: the writer only needs to
	// know that something changed, and reads the current value itself. Nil in a Session literal built by a
	// test, which the non-blocking send tolerates.
	restoreChanged chan struct{}
	// promptSeen records that the shell has sent an OSC 133 marker, so a revive knows it has started its
	// line editor and `cm doctor` knows the shell has integration loaded. Guarded by mu, unlike the tracker it is copied from, which only the pump touches.
	promptSeen bool
	// promptNoted is the pump's own copy of promptSeen, so it takes the lock once rather than per chunk.
	promptNoted bool
	// restoreTaken says the shell's integration took the restore command handed to it in CM_RESTORE_COMMAND,
	// to run or offer itself, so typeCommand types nothing. Guarded by mu.
	restoreTaken bool
	// promptSeenChanged is signalled when promptSeen becomes true, so the manager can record it in the store
	// off the pump. Nil in a Session literal built by a test, which the non-blocking send tolerates.
	promptSeenChanged chan struct{}

	// closed guards teardown, which both the pump ending and an explicit Close can reach.
	closeOnce sync.Once
	done      chan struct{}
	// stopPump ends the shim subscription, which is how Close stops consuming output.
	stopPump context.CancelFunc
	// pumpCtx is what that cancels, held so the pump can open a second subscription with the same
	// lifetime after ttrpc has dropped the first. See resubscribe.
	pumpCtx context.Context
	// releasing records that this server is letting go of a still-live session, so the
	// pump ending is not mistaken for the session ending.
	releasing atomic.Bool
	// keepRecord records that a kill asked for the session's record to survive it, so watch() reports
	// the outcome instead of forgetting an interactive session that ended, and the declared resume
	// command stays what it was when the kill arrived rather than going with the frame the hangup closes.
	//
	// Set by Kill before the shell is stopped, since watch() runs the moment it dies and the frame closes
	// before that, and cleared again if the kill fails with the shell still running.
	keepRecord atomic.Bool
	// shelving records that `cm shelve` is ending the session, so watch() records it as shelved
	// rather than exited or dead. Without it the two writes race, and whichever landed second decided what
	// the session was. Set before the kill, alongside keepRecord, and cleared if the kill fails.
	shelving atomic.Bool
	// shelved is closed when a shelve that ended this session has finished: the processes are gone, watch
	// has dropped the session from the registry, and the record says shelved. What an attached client is
	// told waits for it, so a Restore the client sends straight back revives the session rather than finding
	// the ended one still registered, or starting a copy while the old processes are still exiting. Nil in a
	// Session literal built by a test. See finishShelving.
	shelved     chan struct{}
	shelvedOnce sync.Once
	// retired is closed when watch has recorded the session's outcome and dropped it from the registry, so
	// a shelve can wait for that before saying it has finished. Nil in a Session literal built by a test.
	retired chan struct{}

	// clients counts attached clients for reporting.
	clients atomic.Int64
}

// ResizePolicy decides which of several attached clients sets the session's size.
//
// It only matters with more than one client, which for per-window sessions is unusual but happens
// deliberately: attaching twice to compare, or following a session to watch it.
type ResizePolicy string

const (
	// ResizeLeader gives sizing to the client that last typed. Mouse motion, focus changes, and
	// replies to terminal queries do not count, so a window nobody is using cannot take over.
	ResizeLeader ResizePolicy = "leader"
	// ResizeLastAttach gives sizing to the most recently attached client.
	ResizeLastAttach ResizePolicy = "last-attach"
	// ResizeFirstAttach keeps sizing with the earliest attached client until it leaves.
	ResizeFirstAttach ResizePolicy = "first-attach"
	// ResizeSmallest sizes the pty to fit every client, so nothing is cut off for anyone at the cost
	// of nobody using their full window.
	ResizeSmallest ResizePolicy = "smallest"
)

// clientSize is one attached client's reported size.
type clientSize struct {
	rows, cols     uint16
	xpixel, ypixel uint16
	// order increases with each attach, so first and last can be identified.
	order uint64
	// readOnly clients never own sizing, since a follower reflowing the window it watches is the
	// bug this whole policy exists to avoid.
	readOnly bool
	// version and pid are what the client said about itself, for reporting only.
	//
	// Kept on this entry rather than in a parallel map because it is already the per-attachment record
	// and a second map keyed by the same token would be one more thing for detach to forget to clean.
	// Never used for a decision: both are advisory, an older client sends neither, and reporting an
	// empty value as unknown is better than inferring one.
	version string
	pid     int32
	// configPath is the config file the client resolved, for `cm doctor`. Empty from an older client.
	configPath string
	// instance names the client process, and unlike version and pid it decides something: an attachment
	// whose instance arrives on another Open is one the process has left, whether or not its stream has
	// said so. See dropInstance. Empty from an older client and for an Open that is not a client's own
	// attachment.
	instance string
	// sockets are what the client offers the session's links, by variable, as paths on this machine: its
	// agent under SSH_AUTH_SOCK. See syncLinks.
	sockets map[string]string
	// capabilities is what the client reported it can do, also for reporting only.
	//
	// The zero Set for a client that sent none, which answers capability.Unknown to everything rather
	// than Absent, so a client predating the field is not read as one that refused.
	capabilities capability.Set
	// attachedAt is when this attachment became live, for reporting. Zero for a reservation.
	attachedAt time.Time
	// openedOnAlt records that this client attached while the session was on the alternate screen, so its
	// restore blob described that screen and nothing described the main one.
	//
	// It matters because the blob cannot carry the session's main screen: libghostty serializes the active
	// screen and GhosttyTerminalScreen is a read of which one that is, not a selector. So a client that
	// attaches mid-program has a main screen holding whatever its own window held before, and the ?1049l
	// the program sends on the way out pops the terminal onto it. The symptom is quitting vim and seeing
	// content from before the attach.
	openedOnAlt bool
	// repaint is signalled when the session leaves the alternate screen and this client is one that
	// attached during it. The attach loop selects on it and sends an empty output chunk flagged as a gap,
	// which makes the client drop its resume position and reattach; a fresh attach answers with a
	// serialized screen, which is the recovery wanted.
	//
	// A channel rather than a flag, for the reason evict is one, and the first version of this was the flag:
	// it was consumed by the next output chunk, and a program leaving the alternate screen usually produces
	// no more output, so the repaint waited for a byte that never came. Measured as a test failing about one
	// run in four, which is exactly how often the shell's next write happened to arrive separately.
	repaint chan struct{}
	// lastInputAt is when this client last sent something a person typed. Zero until it does.
	//
	// This is how cm identifies the client someone is actually using, and it is the only signal that
	// works. A client cannot be identified from inside the session: a command's stdout is the shim's
	// pty, which fans out to every attached client, so any escape sequence asking "which client are
	// you" is broadcast to all of them and answered by whichever replies first. That is the duplicate
	// reply bug the query proxy exists to prevent, in a new costume. Focus is no better: cm only hears
	// about focus if the program inside the session enabled DECSET 1004, so a session at a shell prompt
	// reports nothing, and zero focused clients is the ordinary case anyway once the window is behind a
	// browser.
	//
	// Typing has neither problem, because it is causal rather than inferred. A `cm clients upgrade`
	// typed at a prompt reached the shell as keystrokes on one specific attach stream, strictly before
	// the RPC arrived, so the client that sent them is the client that ran the command.
	//
	// Recorded whatever the resize policy is, which is why this is not simply Session.leader. Leadership
	// is only maintained under ResizeLeader, since claimLeadership returns early for the other three
	// policies, and "which window am I in" is a question worth answering under all four. Under the
	// default policy the two agree.
	//
	// Reporting only, and never used for a decision. Sizing still goes through the policy.
	lastInputAt time.Time
	// attached distinguishes a live attachment from a reservation that has not become one yet.
	//
	// Sizing deliberately does not care: reserveClient exists so the session can be resized to a
	// client's size *before* its screen is serialized, which means a reservation must be able to hold
	// a size and win the policy while it is still only a reservation.
	//
	// Answering a terminal query is the opposite. An entry that is not attached yet has no stream to
	// receive the query and no input channel to reply on, so counting it as an answerer means nobody
	// answers at all: cm stays silent because a client appears to be present, and the client never
	// sees the question because it was not subscribed when the query went past. See answererLocked.
	attached bool
}

// Terminal is the terminal state the server maintains for a session.
//
// Declared as an interface so the fanout and reconnect logic can be built and tested
// before the libghostty binding exists, and so tests can substitute a trivial
// implementation instead of a real emulator.
type Terminal interface {
	// Write feeds terminal output to the emulator.
	Write(p []byte) error
	// Restore returns bytes that reproduce the current screen on a fresh terminal.
	Restore() ([]byte, error)
	// Continuation returns the unfinished escape sequence or UTF-8 character the model is holding in its
	// parser, which the screen Restore serializes cannot carry, or nil when there is none.
	Continuation() ([]byte, error)
	// Resize changes the model's size so a restore matches the terminal showing it.
	//
	// cellWidth and cellHeight are one cell in pixels, and they are what lets the model say where an
	// image is: libghostty derives a placement's rows and columns from them. Zero means unknown, which
	// is what a client that reported no pixel size leaves.
	Resize(rows, cols, cellWidth, cellHeight uint16) error
	// SizeReport returns the in-band size report owed to the program for a resize to this size, or
	// nil when the program has not asked to be told about resizes in band (mode 2048).
	//
	// The size is passed in rather than read back, so this can be called before or after Resize and
	// still describe the new size.
	SizeReport(rows, cols uint16) ([]byte, error)
	// TakePending returns bytes the emulator generated that must reach the pty, such as
	// responses to device queries. A program that asks the terminal a question blocks until
	// answered, so these have to be delivered.
	TakePending() [][]byte
	// Title returns the last title the shell reported.
	Title() string
	// Pwd returns the last directory the shell reported, unparsed.
	Pwd() string
	// FocusReporting reports whether the program asked to be told about focus changes.
	FocusReporting() bool
	// OnAltScreen reports whether the model is on the alternate screen, so the server can notice a
	// full-screen program leaving it. A client that attached during one holds no main-screen content.
	OnAltScreen() (bool, error)
	// Placements reports the images drawn on the active screen and where each one sits, so a restore
	// can put them back rather than re-displaying them at the cursor. Read together with Restore,
	// under the same lock, or the screen and the images on it disagree.
	Placements() ([]graphics.Placement, error)
	// KittyKeyboardProtocol reports whether a program has the kitty keyboard protocol enabled, so an
	// event in that encoding is one something asked for rather than one left over from a program that
	// has exited.
	KittyKeyboardProtocol() bool
	// ResetModes puts every mode back to a new terminal's, keeping the content. For a model whose
	// program died without undoing its own, which is what a revived session's replayed log leaves.
	ResetModes() error
	// Modes returns every mode that differs from a new terminal's, keyed as termmodes keys them, so the
	// server can record what a program set. See internal/termmodes.
	Modes() (map[string]int, error)
	// ApplyModes sets modes as a program's sequences would, for an adoption whose replay lost the bytes
	// that set them.
	ApplyModes(values map[string]int) error
	// OpenHistory starts a page-at-a-time walk of the contents from the top of the scrollback. See
	// vt.SessionTerminal.OpenHistory.
	OpenHistory() (vt.HistoryReader, error)
	// Compact runs one bounded step of scrollback compression if the model's output has been quiet long
	// enough, reporting whether another step has work to do. See runCompactor.
	Compact() (more bool, err error)
	// Plain, VT, ANSI, and HTML render the terminal contents, scrollback included, for a history
	// dump.
	Plain() ([]byte, error)
	// Tail renders the last lines as plain text, optionally rejoining soft-wrapped lines. A lines
	// value of zero means everything.
	Tail(lines int, unwrap bool) ([]byte, error)
	TailVT(lines int) ([]byte, error)
	VT() ([]byte, error)
	ANSI() ([]byte, error)
	HTML() ([]byte, error)
	// Close releases emulator resources.
	Close() error
}

// resumeState is what a client gets back when it returns after a dropped stream.
//
// Both fields live on the per-attachment size entry, which is deleted on detach and rebuilt on attach, and
// both describe the window rather than the connection: the same terminal is coming back, so it is still where
// it was in the attach order and it is still the one somebody was typing in.
type resumeState struct {
	order       uint64
	lastInputAt time.Time
}

// maxResumeOrders bounds how many dropped clients a session remembers a place for.
//
// An entry is consumed only if that client comes back, so a session whose clients keep dropping without
// returning would otherwise accumulate one per process forever. Far above the number of clients any real
// session has, and the cost of forgetting is only that a returning client is treated as new.
const maxResumeOrders = 32

// maxHeldTail bounds the trailing partial sequence the pump will hold.
//
// A bound is needed for two different reasons, and the second is why it is small.
//
// A program can emit an introducer and then stop, and holding those bytes forever would withhold session
// output on a stream that is never going to complete the sequence. That argues only for some bound.
//
// The size argues for a small one: a kitty graphics transmission is an APC carrying a payload chunked at
// about 4 KiB, so a partial one is routinely larger than any query or prompt marker. Holding those would
// delay every image and buffer megabytes, and it would buy nothing, because the graphics scanner already
// reassembles a transmission across chunks. 256 bytes covers every sequence the scanners here care about,
// the longest being an XTGETTCAP request, and leaves graphics to the code that already handles it.
//
// Past the bound the tail is passed through, which is the behavior that existed before any holdback: no
// worse than it was, and it keeps a pathological stream from stalling a session.
const maxHeldTail = 256

// sessionOpt sets up state a session cannot derive for itself.
//
// Only adoption uses these. A session created from scratch has nothing to recover: its shell has not
// run yet, so every derived value is genuinely zero.
type sessionOpt func(*Session)

// withRecoveredCommands seeds the OSC trackers from a previous server's output.
//
// Two things are being handed over, and the trackers carry both. The state is what `cm list` shows, so a
// session that was running `make` still says so after a restart instead of going blank. The trackers'
// held-back fragments are the subtler half: the pump resumes at a position the shim chose, which can
// fall inside a sequence, and a tracker starting empty there reads the tail of that sequence as ordinary
// output and misses the next real marker with it.
//
// records are built by the caller from the replay rather than here, and the trackers handed over already
// drained, because Take drains: a report left in a tracker would be applied again by the first chunk of
// live output, restating a state the program had moved on from.
func withRecoveredCommands(
	cmds osc.CommandTracker, reports osc.ReportTracker, statuses osc.StatusTracker, records progstatus.Records,
) sessionOpt {
	return func(s *Session) {
		s.commands = cmds
		s.reports = reports
		s.statuses = statuses
		s.records = records
		// Both, and equal: command is what callers read, baseCommand is what the next marker is measured
		// against. Seeding only the first would make the next change look like it had already been
		// published, and seeding only the second would leave `list` blank until the shell said something.
		s.command = cmds.State()
		s.baseCommand = s.command
		s.reported = summarize(&s.records)
		// What the pump would conclude from its first chunk, settled now so it does not wait for one: an
		// idle shell may print nothing for hours.
		if cmds.Seen() {
			s.promptSeen = true
			s.promptNoted = true
		}
	}
}

// dialShim connects to a shim's socket.
func dialShim(socket string) (transport.Conn, shimv1.ShimClient, error) {
	conn, cl, err := transport.DialShim(socket)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to shim at %s: %w", socket, err)
	}
	return conn, cl, nil
}

// newSession connects to a shim and starts consuming its output from fromSeq.
//
// The output subscription deliberately does not use the caller's context. A session
// outlives the request that created it: the client that attached first will detach, and its
// context will be cancelled, but the session must keep consuming so later clients see
// current state. Its lifetime is instead bound to the session, ended by Close.
// fromSeq is in the shim's numbering and clientSeq is in the numbering clients see. They are separate
// parameters because the prompt rewrite changes length, so the position to resubscribe from and the
// position to number the client log from are different numbers describing the same instant. Conflating
// them is what let a resuming client ask its new server for a position past the end of that server's
// log, where seqlog clamps forward and the bytes in between are lost.
//
// opts carry what only adoption has: state a previous server had derived and this one recovered. They
// are applied before the pump starts, which is why they are constructor arguments rather than setters:
// a session whose pump is already running is being fed the live stream, and writing derived state into
// it from another goroutine would race the writer that owns it.
// initialTitle decides the title a session starts with, and the model baseline a change is measured from.
//
// The model's own title when the replay found one, and otherwise the record's. A program sets its title
// once and may never set it again, so after a server restart the OSC 2 can lie further back than the shim
// retains, and the model rebuilt from that window has none. The record still has it, because
// persistMetadata wrote it. Without this the session had no live title, so neither the attach's metadata
// nor the restored screen carried one, and kitty showed the client's argv[0], "cm-attach", over a
// long-running nvim while `cm list` printed the stored title and looked right.
//
// The baseline stays the model's, so the program's next real title change is still seen as one.
func initialTitle(rec store.Session, term Terminal) (title, baseTitle string) {
	if term != nil {
		baseTitle = term.Title()
	}
	if baseTitle != "" {
		return baseTitle, baseTitle
	}
	return rec.Title, baseTitle
}

func newSession(
	rec store.Session, term Terminal, fromSeq seq.Shim, clientSeq seq.Log, opts ...sessionOpt,
) (*Session, error) {
	conn, shim, err := dialShim(rec.ShimSocket)
	if err != nil {
		return nil, err
	}

	pumpCtx, stopPump := context.WithCancel(context.Background())

	s := &Session{
		id: rec.ID,
		// Until a caller knows a name for it, which only the manager does.
		label:    paths.FormatSessionID(rec.ID),
		record:   rec,
		conn:     conn,
		shim:     shim,
		term:     term,
		recent:   seqlog.NewAt[seq.Log](DefaultRecentBytes, clientSeq),
		metaSubs: make(map[*metaSub]struct{}),
		// Made here as well as lazily in subscribeHosting, since the server's own tests construct a
		// Session literal to reach the pump seam and a nil map there would panic on the first subscriber.
		hostingSubs: make(map[*hostingSub]struct{}),
		// Positioned at the same offset as the log, since a session adopted after a server restart
		// resumes partway in and a tracker starting from zero would place every boundary wrongly.
		//
		// clientSeq rather than fromSeq: boundaries are recorded from the rewritten bytes, which is what
		// the log numbers, so a boundary stored in the shim's numbering would be off by the rewrite.
		boundaries: newBoundaryTrackerAt(clientSeq),
		// Not positioned like the boundary tracker above, because an image is addressed by the id the
		// program chose rather than by a position in the stream.
		//
		// Empty here, and adoption replaces it: see withGraphicsStore. This used to say that an adopted
		// session starts with no images and regains them as the program transmits, "the same bound the model
		// has on its own storage", and that was wrong in the part that mattered. The model does *not* have
		// that bound, because adoption rebuilds it by replaying the shim's retained history. So the model had
		// the images and this store did not, and since libghostty's formatter does not re-emit them, a client
		// attaching after a restart received a screen of placements with nothing to resolve. The image was
		// blank and nothing said why.
		gfxStore:    graphics.NewStore(0),
		log:         cmlog.Discard(),
		clientSizes: make(map[*attachToken]*clientSize),
		evicts:      make(map[*attachToken]chan struct{}),
		queries:     make(map[*attachToken]chan []byte),
		hosting:     make(map[string]int),
		lastSeq:     fromSeq,
		// The model has consumed nothing, and where "nothing" is depends on where the log starts: an
		// adopted session resumes partway in. Leaving this at zero would make the first fresh attach
		// stream from the very beginning of the numbering, replaying output the serialized screen
		// already shows.
		//
		// clientSeq, because this is a position in the client log: attach streams from it after replaying
		// a screen, and the log numbers rewritten bytes.
		modelSeq: clientSeq,
		// The size buildTerminal made the model, so NoteCellSize has a layout to preserve before any
		// resize has happened.
		modelRows: uint16(rec.Rows),
		modelCols: uint16(rec.Cols),
		done:      make(chan struct{}),
		shelved:   make(chan struct{}),
		retired:   make(chan struct{}),
		stopPump:  stopPump,
		pumpCtx:   pumpCtx,
		// From the record, so a declaration survives a server restart and reaches a revived session.
		resume:         rec.Resume,
		typed:          rec.Typed,
		onRestoreFrame: rec.OnRestoreFrame,
		restoreChanged: make(chan struct{}, 1),
		// From the record for the same reason: an idle shell adopted by a restarted server has no marker
		// left in the replayed window to say it has integration.
		promptSeen:        rec.PromptSeen,
		promptNoted:       rec.PromptSeen,
		promptSeenChanged: make(chan struct{}, 1),
		modeTracker:       termmodes.NewTracker(nil),
		modesChanged:      make(chan struct{}, 1),
	}
	s.title, s.baseTitle = initialTitle(rec, term)

	// Before the subscription, so nothing derived can land after the live stream has started.
	for _, opt := range opts {
		opt(s)
	}

	sub, err := shim.Subscribe(pumpCtx, &shimv1.SubscribeRequest{FromSeq: uint64(fromSeq)})
	if err != nil {
		stopPump()
		conn.Close()
		return nil, fmt.Errorf("subscribing to shim for %s: %w", rec.ID, err)
	}

	go s.pump(sub)
	// Expires proxied queries a client never answered, which is what keeps one unanswerable question from
	// holding every reply behind it. Ends with the session, via s.done.
	go s.runRequestSweeper()
	// Compresses the model's scrollback once output is quiet. Ends with the session, via s.done.
	go s.runCompactor()
	return s, nil
}

// pump consumes the shim's output stream, fans out to clients, and feeds the terminal model.
//
// This is the only writer to terminal state, so the emulator needs no locking of its own.
//
// Clients are woken before the emulator is fed, and that order is the point rather than an
// incidental detail. The terminal model is a derived cache: it exists for screen restore and for
// `cm read`, and no live client's output depends on it being current. Feeding it first put its cost
// in front of every keystroke's response, which was measurable and was reported as cm feeling slow
// in one direction only. `less` paging up emits a home plus reverse index per line, and a reverse
// index with the cursor on the top row was costing 14ms in the emulator against 10us for the same
// sequence anywhere else, so a half page spent about 350ms before the first byte reached the
// terminal. Paging down emits plain lines and was unaffected, which is why only "up is slow" was
// visible. The emulator cost itself is fixed separately, in how libghostty is built; this ordering
// is what keeps a slow model from being a slow session.
func (s *Session) pump(sub shimv1.Shim_SubscribeClient) {
	defer s.finish()

	for {
		out, err := sub.Recv()
		if err != nil {
			// A stream ttrpc gave up on is not a session ending, and treating it as one stranded a live
			// shell: finish asks the shim for an exit status, is told twenty times that it has not exited,
			// and records exit code -1 with the log closed, while the shim and the shell carry on with
			// nothing able to reach them.
			//
			// ttrpc closes a stream whose consumer has not drained within a second, and this consumer does
			// real work per chunk: the log append, the graphics transform, feeding the emulator. See
			// TestASlowConsumerLosesTheStream in internal/transport.
			if transport.IsStreamFull(err) {
				next, resubErr := s.resubscribe()
				if resubErr != nil {
					s.log.Error("resubscribing to the shim after a dropped output stream failed",
						"session", s.id, "error", resubErr)
					return
				}
				sub = next
				continue
			}
			// The stream ends when the shell exits or the shim goes away. Either way this
			// session is over; which one is recorded by finish via a State call.
			return
		}

		s.processChunk(out.Data, seq.Shim(out.Seq))
	}
}

// resubscribe reopens the shim's output stream where the pump has consumed to.
//
// lastSeq is exactly that position and is what this field exists for: a restarting server resumes from
// it, and a dropped stream is the same question asked within one process. The shim retains its log, so
// the bytes the stream was carrying when it died arrive again rather than being lost.
//
// Called only from pump, on pump's goroutine, which is what makes clearing the held tail safe.
func (s *Session) resubscribe() (shimv1.Shim_SubscribeClient, error) {
	from := s.LastSeq()
	// Dropped rather than kept, because lastSeq deliberately does not count a partial sequence held back
	// for the next chunk. The shim will send those bytes again, so keeping this copy would prepend them to
	// themselves and corrupt the sequence they were held to complete.
	s.outPartial, s.outPartialSeq = nil, 0
	s.log.Warn("the shim's output stream was dropped, resubscribing",
		"session", s.id, "from_seq", uint64(from))
	return s.shim.Subscribe(s.pumpCtx, &shimv1.SubscribeRequest{FromSeq: uint64(from)})
}

// processChunk is one chunk of shim output, from arrival to the model.
//
// Extracted from pump so the ordering in it can be tested directly. The pump reads from a ttrpc stream, so
// the alternative was driving a real shim for every question about what a chunk does, which cannot express
// "this chunk ends inside a sequence" without racing a pty.
//
// Called only from pump, on pump's goroutine, which is what lets promptPartial and the trackers go without
// locks.
func (s *Session) processChunk(raw []byte, rawSeq seq.Shim) {
	// Recorded before anything reads the chunk, so a reply the emulator produces from it can name the
	// chunk its query came from. The shim keeps the pty's foreground process group per chunk and uses that
	// to drop a reply whose asker has gone; see Session.WriteReply in internal/shim.
	s.mu.Lock()
	s.chunkSeq = rawSeq
	s.chunkAt = time.Now()
	s.mu.Unlock()

	// A chunk ending inside an escape sequence is trimmed, and the tail waits for the rest.
	//
	// Everything below reads whole sequences or none, which several scanners assumed and only the OSC 133
	// trackers arranged for themselves. Done here, before the graphics transform, so the held bytes are
	// still the shim's and lastSeq can decline to count them; a restarting server resubscribes from before
	// them and the shim sends them again, which matches a log that never received them.
	//
	// data replaces raw for the rest of this function. Using raw anywhere below would feed a consumer
	// bytes the log is not going to receive yet, which is how the two numbering spaces drift.
	data := raw
	base := rawSeq
	if len(s.outPartial) > 0 {
		// Prepended, so the sequence is whole again and its position is where the partial began.
		data = append(s.outPartial, raw...)
		base = s.outPartialSeq
		s.outPartial = nil
	}
	if held := ansi.PartialTailLen(data); held > 0 && held <= maxHeldTail {
		s.outPartial = append([]byte(nil), data[len(data)-held:]...)
		s.outPartialSeq = base + seq.Shim(len(data)-held)
		data = data[:len(data)-held]
	}
	if len(data) == 0 {
		// The whole chunk was the start of a sequence. Nothing has been consumed, so nothing advances:
		// not the trackers, not the log, not lastSeq.
		return
	}

	// Track what the shell says about itself from the bytes as the shell sent them, before the
	// rewrite below, so the markers are read exactly as written.
	//
	// This is where "is a command running" comes from. The shell reports it via OSC 133 as part of
	// its normal output, so cm reads it in passing rather than asking the shell to maintain it: zmx
	// needed shell hooks writing a label for the same information.
	//
	// Kept ahead of the append so a waiter sees a command start no later than the output it
	// produced. A client that learned of output first and of the command afterwards could observe
	// a command's own bytes while the session still claimed to be idle.
	// Fed regardless of nesting, so the trackers stay in sync with the byte stream: a chunk
	// skipped here can split a sequence across the resume and leave the next real report
	// unrecognizable. What nesting suppresses is the attribution, inside noteCommand and
	// noteReport, not the parsing.
	//
	// cm's own sequence is read first, so a shell's report that it took its restore command is noted no later
	// than a prompt marker in the same chunk: typeCommand reads the two together, and the prompt seen alone
	// would have it type the command into a shell about to run it.
	s.reports.Feed(data)
	if s.reports.TakeRestore() {
		s.mu.Lock()
		s.restoreTaken = true
		s.mu.Unlock()
	}
	changed := s.commands.Feed(data)
	// Apart from the change below, which a prompt marker on its own is not: a shell's first prompt changes
	// no state, and it is the marker a revive waits for. Locked once, on the first, rather than per chunk.
	if !s.promptNoted && s.commands.Seen() {
		s.promptNoted = true
		s.mu.Lock()
		s.promptSeen = true
		s.mu.Unlock()
		select {
		case s.promptSeenChanged <- struct{}{}:
		default:
		}
	}
	if changed {
		s.noteCommand()
	}

	// cm's own sequence and the program status protocol, read from the same stream for the same reason: a
	// program writes them straight to the pty, which costs nothing, where shelling out to `cm report` from a
	// prompt hook costs about 23ms twice per command. That was measured before choosing this design, and it
	// is the whole reason the sequence exists rather than only the command. cm's own was fed above.
	s.statuses.Feed(data)
	s.noteStatus()

	// A client announcing that it is attached inside this session rides the same sequence, and is drained
	// separately because it is not a statement about the shell. Read here rather than anywhere else for
	// the reason the whole mechanism exists: a client on the far side of an ssh has no way to tell the
	// server, so its own output is the only channel that reaches this session. See noteNesting.
	//
	// Fed regardless of nesting, like the trackers above: an announcement from a deeper hop passes through
	// every pty on the way out, and each parent needs it to hand its own detach key on.
	// Frames before announcements, which is the ordering that matters when both arrive in one chunk: a client
	// announcing itself inside a command has to find that command's frame already open, or it binds to
	// nothing and becomes uncollectable.
	for _, f := range s.reports.TakeFrames() {
		s.noteFrame(f)
	}

	for _, n := range s.reports.TakeNesting() {
		s.noteNesting(n)
	}

	// Terminal queries are deliberately *not* removed from the stream, and two earlier versions of
	// this code removed them, so the reasons are worth recording.
	//
	// The first stripped them unconditionally to make cm the only answerer. That fixed a duplicate
	// DA1 reply but left the real defect, cm injecting answers mid-read of an unrelated program, and
	// it silenced queries an attached terminal was going to answer. The second stripped only what cm
	// answered, which was correct about who answers and wrong about byte counts: removing bytes makes
	// the client log shorter than the shim's numbering accounts for, which inverted the resume
	// ordering and clamped a reconnecting client into the middle of an escape sequence.
	//
	// So the stream is forwarded verbatim, and the fix is in *who writes replies* instead. cm is now
	// the only writer of a reply to this pty: it answers what its model can answer, and for a query
	// only a real terminal can answer it asks one client and relays what comes back. A client never
	// answers directly, so a query reaching several clients, or reaching one twice across a restart,
	// cannot produce a second answer.
	//
	// Kitty graphics is taken out of the stream and re-emitted by cm, which is the one protocol cm
	// consumes rather than forwards. The reason is that a transmission may name a *file* and the
	// file is consumed once, so forwarding one lets the program and the real terminal race for it:
	// the reported "EBADF ... No such file or directory" on exactly the probes that name a path.
	// See docs/architecture.md on what cm presents itself as.
	//
	// Ahead of the prompt rewrite because a graphics payload is arbitrary base64 that may contain
	// the bytes the rewrite matches on, and rewriting inside a payload would corrupt the image.
	//
	// Ahead of noteQueries too, and that ordering is load-bearing rather than incidental. cm rewrites
	// a graphics query when it resolves a transfer, so the command the *terminal* is asked is not the
	// one the program wrote. noteQueries has to register the rewritten form, or the reply arriving
	// from the terminal is matched against a question nobody asked and discarded as unsolicited. This
	// used to run after noteQueries, on the reasoning that a graphics command was not a proxied query
	// at all, which stopped being true when a=q joined the terminal-only set.
	gfxData := data
	if segs := s.gfxScan.Scan(data); segs != nil {
		gfxData = s.handleGraphics(segs)
	}

	// Registered before the model is fed, which is the load-bearing ordering here. The model
	// generates replies to answerable queries synchronously inside its Write, so a question later in
	// this same chunk must already be outstanding by then or the reply would be written straight to
	// the pty and overtake it. See noteQueries and queueOrWriteReply.
	//
	// Fed the post-graphics bytes for the reason above: these are what reach the terminal, so these
	// are the questions it will answer.
	s.noteQueries(gfxData)

	// Forcing redraw=0 into prompt markers before anything else sees them. A multiplexer
	// sits between the shell and the outer terminal, so a terminal that trusts the shell to
	// repaint its prompt clears it and never gets a usable repaint back.
	rewritten := osc.RewritePromptRedraw(gfxData)

	// Command boundaries come from the rewritten bytes, not the originals.
	//
	// This is the load-bearing ordering in this function, and getting it wrong is silent. The log
	// below numbers exactly these bytes, and RewritePromptRedraw can make a prompt marker nine bytes
	// longer than the shell sent, so feeding the pre-rewrite chunk instead would drift every
	// recorded position by nine bytes per prompt and a read would start mid-sequence. Fed here
	// rather than beside s.commands.Feed above for that reason alone.
	s.boundariesMu.Lock()
	s.boundaries.Feed(rewritten)
	s.boundariesMu.Unlock()

	// Appending both records the output for later subscribers and wakes current ones.
	// A slow client cannot stall the session: it simply falls behind and is told there
	// is a gap if the window passes it.
	s.recent.Append(rewritten)

	// The window resumePoints documents: the chunk is in the log and lastSeq does not account for it
	// yet. No lock closes it, so a test widens it instead.
	fault.At(fault.AfterLogAppend)

	// Two sequence numbers, deliberately, because the transforms above change the length: the
	// prompt rewrite lengthens, and the query strip shortens.
	//
	// lastSeq tracks the shim's numbering, since it is the position to resubscribe from after
	// a restart, and the shim knows nothing about either transform. It is therefore computed from
	// `data`, never from the stripped or rewritten bytes. Clients are served from s.recent,
	// which numbers what they actually receive.
	//
	// `data` rather than out.Data, and the difference is a partial prompt marker held back at the top
	// of the loop. Those bytes are still the shim's, so declining to count them is exactly right: a
	// restart resubscribes from before them and the shim sends them again, matching a log that never
	// received them. Counting them would skip them on the next server, which is the same hole this
	// pair of numbers exists to prevent.
	//
	// Conflating them desynchronizes the two by however much the rewrite added, which puts a
	// client's resume position inside an escape sequence and slices the ESC off the front of
	// it. The visible result is a cursor move rendering as literal text beside the prompt.
	s.mu.Lock()
	// Counted from what was consumed rather than from what arrived, so bytes held back for an
	// unfinished marker are re-sent after a restart instead of being skipped.
	s.lastSeq = base + seq.Shim(len(data))
	s.mu.Unlock()

	// The model is fed gfxData rather than out.Data, which is a change from feeding the shell's
	// original bytes and is required rather than incidental: a graphics command cm removed from the
	// client stream must also be removed from what the model sees, or the model would store an image
	// from a command naming a file it cannot read, and its idea of the screen would disagree with
	// every client's. The inlined replacement cm produced is in gfxData, so both see the same thing.
	//
	// The prompt rewrite is still not applied here, which is the existing asymmetry this preserves:
	// the model gets the markers as the shell wrote them, and only clients see redraw=0.
	// The model-lag window: clients have this chunk and the model does not. Both bugs that lived here
	// were found by chance, one at about one attach in eight.
	fault.At(fault.BeforeModelFeed)

	s.feedTerminal(gfxData, s.recent.Next())
	s.noteModes(gfxData, base)
}

// modelMovedLocked returns a channel closed the next time the model advances or is discarded.
func (s *Session) modelMovedLocked() chan struct{} {
	if s.modelMoved == nil {
		s.modelMoved = make(chan struct{})
	}
	return s.modelMoved
}

// wakeModelWaitersLocked releases everything waiting on modelMovedLocked.
func (s *Session) wakeModelWaitersLocked() {
	if s.modelMoved != nil {
		close(s.modelMoved)
		s.modelMoved = nil
	}
}

// waitForModelLocked waits, holding termMu on return, until the model has consumed the log up to target.
//
// Reports false when it never will: the session ended, or the model was discarded after a write failed. Called
// and returns with termMu held; mu is taken only while termMu is released, which keeps the lock order.
func (s *Session) waitForModelLocked(target seq.Log) bool {
	for s.modelSeq < target {
		moved := s.modelMovedLocked()
		s.termMu.Unlock()
		select {
		case <-moved:
		case <-s.done:
			s.termMu.Lock()
			return false
		}
		s.mu.Lock()
		gone := s.term == nil
		s.mu.Unlock()
		s.termMu.Lock()
		if gone {
			return false
		}
	}
	return true
}

// imagesFor builds the image half of a restore for a client that has just said it can draw them.
//
// The same bytes the restore would have carried, and in the same order: transmissions rewritten to a=t so
// they store without drawing, then placements as a=p positioned with CUP inside DECSC/DECRC. Nothing here
// paints text, and the cells an image covers hold none of their own, because a program that draws one moves
// the cursor past it. So these can arrive after the screen without disturbing it.
//
// Marks the attachment as drawing images, so a later restore for the same client carries them inline rather
// than needing this again.
//
// Empty when there is nothing on screen, which is the common case: an answer arrives for every attach and
// most sessions hold no images.
// drawsImages reports whether this client's terminal said it can draw images.
//
// Only a yes counts, which is the safe direction for the two callers that send bytes: an unanswered probe must
// not be sent an image.
//
// Read under the lock because two goroutines touch it: the request loop sets it when the terminal answers,
// and the output loop reads it for every chunk it forwards.
func (s *Session) drawsImages(tok *attachToken) bool {
	if tok == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return tok.images == imagesYes
}

// noteImagesAnswer records what a client's terminal answered.
//
// A no is recorded as well as a yes, which is what lets the query proxy tell a terminal that cannot draw from
// one that has not answered yet.
func (s *Session) noteImagesAnswer(tok *attachToken, draws bool) {
	if tok == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if draws {
		tok.images = imagesYes
		return
	}
	tok.images = imagesNo
}

func (s *Session) imagesFor(tok *attachToken) []byte {
	if tok == nil {
		return nil
	}
	s.mu.Lock()
	tok.images = imagesYes
	term := s.term
	cellHeight := s.gfxCellHeight
	s.mu.Unlock()
	if term == nil {
		return nil
	}
	// Everything this client could have been sent so far. The caller is the client's own attach loop, which
	// has stopped stripping by now, so any chunk past it is forwarded with its images intact.
	sent := s.recent.Next()

	transmissions := s.graphicsRestore()
	if len(transmissions) == 0 {
		return nil
	}

	// Read under termMu for the reason attach does: a placement read while the pump is advancing the model
	// names a row the client is not looking at yet.
	//
	// And only once the model has consumed what this client was sent. The pump delivers a chunk before it
	// feeds the model, and the client loop strips images from a client that has not answered yet, so an
	// answer landing between the two found the transmission in the store and no placement in the model.
	// The push came out empty, the stream had been stripped, and the client never got the image. The wait
	// is the model lag, one chunk's write.
	s.termMu.Lock()
	if !s.waitForModelLocked(sent) {
		s.termMu.Unlock()
		return nil
	}
	placements, err := term.Placements()
	s.termMu.Unlock()
	if err != nil {
		// Costs the pictures on this attachment and nothing else, which is the same trade attach makes.
		s.log.Warn("reading image placements for a late send failed, images will be missing",
			"session", s.label, "error", err)
		return nil
	}
	if len(placements) == 0 {
		// Images are stored but none is on the active screen, which is what a full-screen program looks
		// like. Sending transmissions alone would be payload for no picture.
		return nil
	}
	return append(transmissions, graphics.PlaceCommands(placements, cellHeight)...)
}

// graphicsRestore builds the commands that re-send this session's images to an attaching client.
//
// Empty when nothing has been transmitted, which is the common case and costs one map read.
//
// Sent to every attaching client rather than tracked per client. zellij keeps per-client state so it can
// skip re-sending to a client that already has an image, which is worth it there because it re-emits
// every frame; cm sends only on attach, so the bookkeeping would cost more than the bytes it saves. The
// consequence is that a second client attaching to a session receives the images again, which is correct
// rather than merely acceptable: it has never seen them.
func (s *Session) graphicsRestore() []byte {
	// Nil for a Session built field by field rather than through newSession, which several tests do to
	// hold an exact intermediate state. Treated as "no images" rather than fixed up, for the same reason
	// the evicts map is created lazily on attach: a panic here would surface a long way from the missing
	// line that caused it.
	if s.gfxStore == nil {
		return nil
	}
	rt := s.gfxStore.Retransmissions()
	if len(rt) == 0 {
		return nil
	}
	var out []byte
	for _, r := range rt {
		out = append(out, r.Bytes...)
	}
	s.log.Debug("re-sending graphics images on attach",
		"session", s.label, "images", len(rt), "bytes", len(out))
	return out
}

// handleGraphics consumes the graphics commands found in a chunk and returns the bytes to forward.
//
// Each command is resolved and re-emitted rather than passed through. A transmission naming a file is
// read here and rebuilt carrying its data, so the terminal receives something it can satisfy without
// racing cm for a single-use file. A payload is kept so the image can be re-sent on a later attach.
//
// A command cm cannot resolve is dropped rather than forwarded, and that is deliberate: forwarding it
// would put the program and the terminal back in the race this exists to remove, and the program has a
// fallback for a declined medium. `kitten icat` negotiates stream and exits 0 when a medium is refused,
// measured against a control of the same kitty with no cm.
// Segments are walked in order rather than emitting the ordinary bytes and then the commands, and the
// difference is a corruption rather than a nicety: a chunk of "text cmd text" rebuilt the wrong way puts
// the command after all of the text. Observed in a sandbox as a refused command's payload printed on the
// prompt line, with the probe beside it arriving payload-free and kitty answering
// "ENODATA: Insufficient image data: 0 < 3".
func (s *Session) handleGraphics(segs []graphics.Segment) []byte {
	out := make([]byte, 0, 256)

	// Same reason as graphicsRestore: a Session built field by field has no store, and dropping the
	// bookkeeping is better than panicking on the output path, where the failure would end the session.
	store := s.gfxStore

	for _, seg := range segs {
		if !seg.Graphics {
			out = append(out, seg.Data...)
			continue
		}

		// Named before anything else sees it, when the program named nothing.
		//
		// icat's transfers carry no i= at all, so without this the terminal picks the id and cm cannot
		// speak about the image afterwards: a restore needs an id for a=p, and a second terminal
		// attaching later would have picked a different one. Measured against the reported command,
		// which is why this is here rather than a nicety: the image displayed live and then could not
		// be replayed to any other client, because cm had nothing to call it.
		//
		// Only the first chunk of a transmission gets one. A continuation carries no identity by design
		// and the terminal appends it to the image it is loading, which is the same rule cm's own store
		// follows.
		cmd := seg.Cmd
		if cmd.IsTransmission() && !s.gfxLoading {
			if _, _, named := cmd.Key(); !named {
				s.gfxNextID++
				cmd = graphics.WithImageID(cmd, graphics.FirstUnclaimedID+s.gfxNextID)
			}
		}
		if cmd.IsTransmission() {
			s.gfxLoading = cmd.More
		}

		resolved, err := graphics.ReadTransfer(cmd)
		if err != nil {
			// Dropped, and the whole command goes with it. Emitting any part of it is what produced the
			// leak above, and forwarding all of it would put the program and the terminal back in the
			// race for a single-use file.
			//
			// Logged rather than silent, because an image that does not appear is otherwise inexplicable,
			// and swallowed advisory failures are what cm's diagnostic logs are for.
			s.log.Info("declined a graphics transfer",
				"session", s.label, "medium", string(seg.Cmd.Medium), "error", err)
			continue
		}

		recordGraphics(store, resolved)

		out = append(out, resolved.Raw...)
	}
	return out
}

// recordGraphics is the bookkeeping half of handling one graphics command.
//
// Split out so adoption can do it too. A restarting server rebuilds the terminal model by replaying the shim's
// retained history, and the model regains its images from that; cm's own store of the payloads did not, because
// the replay goes straight to the model and never past the interception. A client attaching after a restart
// then got a screen of placements with nothing to resolve them, so the image was blank. libghostty's formatter
// does not re-emit images, which is why this store exists at all.
//
// Nil-tolerant for the reason graphicsRestore is: a Session built field by field in a test has no store, and
// dropping the bookkeeping is better than panicking on the output path.
func recordGraphics(store *graphics.Store, resolved graphics.Command) {
	if store == nil {
		return
	}
	if resolved.IsTransmission() {
		store.Add(resolved)
		return
	}
	if id, byNumber, ok := resolved.Key(); ok {
		// A command that places or otherwise uses an image counts as touching it, so eviction does not drop
		// what is currently on screen.
		store.Touch(id, byNumber)
	}
}

// withGraphicsStore starts the session with a store, for one whose screen was rebuilt before it existed.
//
// Both revivals need it: an adopted session's images come from replaying the shim's retained history, and
// one restored from disk from replaying its persisted log. Creating a session goes through adoption too.
//
// An option rather than a setter called after newSession, which is what it was. newSession starts the pump,
// so the setter replaced the store while live output was already being recorded into it: an image a program
// printed straight away, `cm attach work -- kitten icat pic.png`, went into the store that was then thrown
// away. The client watching live saw it, and every later attach, late push and restore had nothing to send.
// The pump also read the field without the lock the setter wrote it under.
func withGraphicsStore(store *graphics.Store) sessionOpt {
	return func(s *Session) {
		if store != nil {
			s.gfxStore = store
		}
	}
}

// feedTerminal advances the terminal model, recording how far into the log it has consumed.
//
// modelEnd is the log position just past the bytes being fed. The model is fed the shell's original
// bytes while the log holds the rewritten ones, so the two differ in length; what is recorded is the
// log position the model's screen now corresponds to, which is what attach needs to stream from.
//
// Its own method because the pair must be atomic with respect to attach. attach serializes a screen
// and picks a position to stream from, and if it could see the model updated but the position not
// yet, it would replay a chunk the client is also about to receive.
func (s *Session) feedTerminal(data []byte, modelEnd seq.Log) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		return
	}

	// Read before the write so the transition out of the alternate screen can be seen. Cheap: a mode
	// query rather than a serialization.
	wasOnAlt, altErr := term.OnAltScreen()
	// Published for the reply log. Free: this reading was already taken.
	s.mu.Lock()
	s.chunkOnAlt = wasOnAlt && altErr == nil
	s.mu.Unlock()

	s.termMu.Lock()
	err := term.Write(data)
	if err == nil {
		s.modelSeq = modelEnd
	}
	s.wakeModelWaitersLocked()
	s.termMu.Unlock()

	// A full-screen program has quit. Any client that attached while it was running holds no main-screen
	// content, so the ?1049l in this very chunk has just switched its terminal onto whatever its own window
	// held before the attach. Those clients are flagged for a repaint; the rest are left alone, since a
	// client attached before the program started has the right main screen and repainting it would be a
	// flicker for nothing.
	if err == nil && altErr == nil && wasOnAlt {
		if nowOnAlt, nErr := term.OnAltScreen(); nErr == nil && !nowOnAlt {
			s.markAltScreenLeft()
		}
	}

	if err != nil {
		// A terminal model that cannot keep up would make restores wrong, but dropping the
		// session over it would be worse: live output still works. Give up on restores instead
		// by discarding the model.
		s.log.Error("terminal model failed, screen restore disabled for this session",
			"session", s.label, "error", err)
		s.mu.Lock()
		s.term = nil
		s.mu.Unlock()
		// Again, now that the model is gone: a waiter woken by the write above may have looked before term
		// was cleared and gone back to waiting for a model that will never advance.
		s.termMu.Lock()
		s.wakeModelWaitersLocked()
		s.termMu.Unlock()
		return
	}

	// Both take s.mu, and drainPending calls the shim, so neither may run under termMu.
	s.drainPending()
	s.noteMetadata()
}

// finish records the session's outcome and releases subscribers.
//
// Skipped entirely when the server is merely letting go of a live session: the shim is still
// holding a running shell, and recording an outcome would tell the next server the session is
// over when it is not.
func (s *Session) finish() {
	if s.releasing.Load() {
		s.closeOnce.Do(func() { close(s.done) })
		return
	}

	// Ask the shim why the stream ended. A shell that exited has a status worth reporting; an
	// unreachable shim means the outcome is unknown.
	//
	// Retried briefly, because the shim exits once its shell does and the output stream closes at the
	// same moment. Asking once loses the race often enough that every normally-exiting session was
	// recorded as "dead" with no status, which is both wrong and indistinguishable from a shim that
	// really did vanish.
	code, exited := 0, false
	for attempt := range 20 {
		st, err := s.shim.State(context.Background(), &shimv1.StateRequest{})
		if err == nil {
			exited, code = st.Exited, int(st.ExitCode)
			if exited {
				break
			}
			// Reachable but not yet reporting an exit, so the shell is still being reaped.
		} else if attempt > 0 && !exited {
			// Gone before answering. Nothing more will be learned by asking again.
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The program exiting ends its working and blocked records, as a prompt does. Only for an exit that
	// really happened: a shim that vanished says nothing about whether the program is still at work.
	if exited {
		s.updateRecords(func(recs *progstatus.Records) bool { return recs.Ended() })
	}

	s.mu.Lock()
	s.ended = true
	s.exitCode = code
	if !exited {
		// Distinguish "shell exited" from "shim vanished" for the caller, using a code
		// that cannot collide with a real exit status.
		s.exitCode = -1
	}
	if s.term != nil {
		s.term.Close()
		s.term = nil
	}
	s.mu.Unlock()

	// Closing releases subscribers once they have drained remaining output, so a client
	// still sees a shell's final bytes before being told the session ended.
	s.recent.Close()

	s.closeOnce.Do(func() { close(s.done) })
	s.stopPump()
	s.conn.Close()
}

// Close stops consuming the shim's output and releases the connection, without terminating
// the shell. Used when a server shuts down: the shim keeps running so the next server can
// adopt it.
//
// Marking the session as being released first is what keeps the pump ending from being
// recorded as the session ending. Without it, a normal server shutdown would mark every live
// session dead and the next server would refuse to adopt them.
func (s *Session) Close() {
	s.releasing.Store(true)
	s.stopPump()
	s.conn.Close()
}

// Releasing reports whether this session is being let go while still alive, rather than
// having ended.
func (s *Session) Releasing() bool { return s.releasing.Load() }

// drainPending sends replies the emulator generated to the pty, in the order the program asked.
//
// These answer questions a program asked the terminal, such as a device status report. Without them a
// program that queried the terminal waits for a reply that never comes, so they are always delivered:
// unconditionally now, where this used to be skipped whenever an attached client looked able to answer.
//
// That condition is gone because clients no longer answer. cm asks a client only for the queries its own
// model cannot answer, and relays the reply itself, so cm is the single writer of every reply on this pty.
// The condition existed to prevent two answerers, and one writer removes the possibility rather than
// managing it. What it cost was four separate bugs, each a case where the election was wrong: a read-only
// follower counted as an answerer and nothing replied; a reserved-but-unattached client counted and
// nothing replied; two attached clients both replied; and across a restart cm replied and the reconnecting
// client replied to the same query from the log.
//
// The ordering is the part that is not obvious and is the reason this defers to a queue. A program that
// asks two questions expects two answers in order, and cm can answer some immediately while others need a
// round trip to a client. Writing the fast one first reorders the conversation, and a program reading
// positionally then takes the wrong answer for its question. That is the recorded `wallfacer -h`
// corruption: wallfacer blocked reading an OSC 11 answer, a zsh prompt hook's CSI 6n was answered by the
// emulator in the meantime, and the cursor report cm injected was consumed by wallfacer as though it were
// the background colour. The real reply then arrived unclaimed and the line editor printed
// ";rgb:2828/2c2c/3434". queueOrWriteReply holds a local reply behind any outstanding question so this
// cannot happen.
//
// TakePending is called unconditionally and before anything else, so the emulator's queue is always
// emptied. Leaving bytes in it would deliver them at some later, unrelated moment.
func (s *Session) drainPending() {
	if s.term == nil {
		return
	}
	s.queueOrWriteReply(s.term.TakePending())
}

// noteMetadata records title and directory changes the shell reported.
//
// Reported values are decoded here rather than stored raw, because a client acting on them needs
// a usable path: OSC 7 sends a percent-encoded URI, and a session that has ssh'd elsewhere
// reports a directory that does not exist locally.
func (s *Session) noteMetadata() {
	if s.term == nil {
		return
	}
	title := s.term.Title()
	rawPwd := s.term.Pwd()

	s.mu.Lock()
	// While a nested attach is running in this session, these values came from the child and say
	// nothing about this session. Rebaselined rather than merely ignored, and that is the whole
	// difference between a fix and a fix that looks like one: the model has genuinely absorbed the
	// child's OSC 7 and OSC 2, so leaving the previous baseline in place would make the child's
	// value look like a fresh change on the first call after the nesting ends, publishing it then
	// instead of now.
	if len(s.hosting) > 0 {
		s.rawPwd = rawPwd
		s.baseTitle = title
		s.mu.Unlock()
		return
	}
	titleChanged := title != s.baseTitle
	pwdChanged := rawPwd != s.rawPwd
	if titleChanged {
		s.baseTitle = title
		s.title = title
	}
	if pwdChanged {
		s.rawPwd = rawPwd
		s.cwdURI = rawPwd
		if cwd, ok := osc.ParseCwd(rawPwd); ok {
			s.cwd = cwd
		} else {
			s.cwd = osc.Cwd{}
		}
	}
	cwd := s.cwd
	command := s.command
	reported := s.reported
	s.mu.Unlock()

	if !titleChanged && !pwdChanged {
		return
	}
	// The command state is included even though this call is about the title and directory: a
	// Metadata is a snapshot of everything a session reports, so omitting it here would publish a
	// zero value and make a client think nothing was running.
	s.publishMetadata(Metadata{Title: title, Cwd: cwd, Command: command, Reported: reported})
}

// noteCommand records a change in what the shell reported running, and tells clients.
//
// Published like title and cwd, because a terminal emulator wants the same kind of reaction to it: a
// tab can show what is running, and a close confirmation needs to know whether anything is.
func (s *Session) noteCommand() {
	state := s.commands.State()

	s.mu.Lock()
	// A nested attach means this marker came from the child session, not this shell. Only the
	// baseline moves, so the published value stays this session's own and the child's last command
	// is not republished as a change the moment the nesting ends.
	//
	// Freezing command also freezes command.Runs, which is the point rather than a side effect.
	// Those counters exist so a `send --wait` can tell the caller's own work from the state a
	// session was already in, and a child's commands incrementing the parent's count is what let a
	// `cm wait` on the parent be satisfied by the child.
	if len(s.hosting) > 0 {
		s.baseCommand = state
		s.mu.Unlock()
		return
	}
	if state == s.baseCommand && state == s.command {
		s.mu.Unlock()
		return
	}
	s.baseCommand = state
	s.command = state
	title, cwd, reported := s.title, s.cwd, s.reported
	s.mu.Unlock()

	s.publishMetadata(Metadata{Title: title, Cwd: cwd, Command: state, Reported: reported})
}

// Command reports what the shell last said it was running.
func (s *Session) Command() osc.CommandState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.command
}

// noteStatus applies what one chunk of output said about the program's status: cm's own report, and the
// program status reports with the prompts between them.
//
// Routed through updateRecords like a `cm report` call, so a sequence and an RPC are indistinguishable
// once received. They are two transports for one statement, and keeping one destination means a waiter
// cannot see different behavior depending on which the reporter happened to use.
func (s *Session) noteStatus() {
	legacy, hasLegacy := s.reports.Take()
	events := s.statuses.Take()
	if !hasLegacy && len(events) == 0 {
		return
	}
	// A report arriving while a nested attach is running was written by a program inside the child,
	// which reached this pty only because the child's output passes through it. Dropped rather than
	// baselined: unlike a title or a directory this is an event rather than a value, so there is no
	// baseline to keep, and the child's own server has already recorded it against the right session.
	// The child's prompts are dropped for the same reason: they end the child's records, not these.
	//
	// This is the case that made the bug more than cosmetic. With `cm wait outer --until blocked`
	// running, a blocked report sent into the inner session satisfied the outer wait.
	s.mu.Lock()
	nested := len(s.hosting) > 0
	s.mu.Unlock()
	if nested {
		return
	}
	var lp *osc.Report
	if hasLegacy {
		lp = &legacy
	}
	now := time.Now()
	s.updateRecords(func(recs *progstatus.Records) bool {
		return applyStatusChunk(recs, lp, events, now)
	})
}

// setReported records what `cm report` said, as a report about the session's root record. An empty state
// clears every record, so the session falls back to what cm derives. A Progress of zero is zero percent;
// -1 is none.
//
// A time that is already set is kept: that is a report recovered at adoption, and it has to keep the
// moment it was made rather than claim to be current.
func (s *Session) setReported(r Reported) {
	if r.At.IsZero() {
		r.At = time.Now()
	}
	if r.State == "" {
		r.State = "clear"
	}
	s.updateRecords(func(recs *progstatus.Records) bool { return recs.Apply(recordFromReport(r, false)) })
}

// updateRecords changes the session's records and, when their summary says something new, publishes it.
//
// Published like the derived state, because a terminal emulator or a waiting script reacts to it the same
// way.
func (s *Session) updateRecords(change func(*progstatus.Records) bool) {
	s.mu.Lock()
	if !change(&s.records) {
		s.mu.Unlock()
		return
	}
	r := summarize(&s.records)
	if r.sameStatement(s.reported) {
		// A record changed without changing what the session says, such as a working child beneath a
		// blocked one. Kept current, timestamp included, but not counted as a change.
		s.reported = r
		s.mu.Unlock()
		return
	}
	s.reported = r
	// Counted on every change, so a wait can tell a state describing the caller's own work from the state
	// the session was already in. Incremented for a clear too: withdrawing a report is a change like any
	// other, and a caller waiting after one still needs to know something happened.
	s.reportRuns++
	title, cwd, cmd := s.title, s.cwd, s.command
	s.mu.Unlock()

	s.publishMetadata(Metadata{Title: title, Cwd: cwd, Command: cmd, Reported: r})
}

// Reported returns what a program in the session last said about itself.
func (s *Session) Reported() Reported {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reported
}

// SnapshotFrom returns the session's retained output from a sequence number.
//
// Raw bytes, so a caller can either render them or hand them over as they are. Rendering needs a
// terminal model built at the right size, which the manager owns rather than the session, since a
// session's own model holds the *current* screen and replaying into it would corrupt what clients see.
//
// gap reports that output at or after from had already been trimmed, so the result starts later than
// asked for.
func (s *Session) SnapshotFrom(from seq.Log) (data []byte, gap bool) {
	return s.recent.Snapshot(from)
}

// Size reports the dimensions to render a snapshot at.
//
// From the record rather than from a live client, because a snapshot may cover output produced when a
// different client was attached, or none was. The record is what the session was created or last
// resized at, which is the width the bytes were wrapped for. Falls back to a conventional size, matching
// what the replay-from-disk path does for the same reason.
func (s *Session) Size() (rows, cols uint16) {
	rows, cols = uint16(s.record.Rows), uint16(s.record.Cols)
	if rows == 0 || cols == 0 {
		return 24, 80
	}
	return rows, cols
}

// newBoundaryTrackerAt builds a boundary tracker positioned at a starting offset.
//
// A helper rather than two lines inline, so the pairing of construction and positioning is in one place:
// a tracker built without SetPosition silently records every boundary as an offset from zero, which for
// an adopted session is wrong by however far into its life the server restarted.
// fromSeq is in the log's numbering, which is the trap this function exists to make explicit:
// boundaries are recorded from the rewritten bytes, and taking them from the pre-rewrite stream drifts
// by nine bytes per prompt marker. internal/osc still counts in plain uint64, so the space stops here.
func newBoundaryTrackerAt(fromSeq seq.Log) *osc.BoundaryTracker {
	t := osc.NewBoundaryTracker(0)
	t.SetPosition(uint64(fromSeq))
	return t
}

// ErrNoCommandBoundaries reports that a session has never bracketed a command, so there is no position
// to read back from.
//
// Its own error because the cause is almost never "nothing ran". A shell with no OSC 133 integration
// loaded reports no markers at all, which is the same condition `cm doctor`'s no-shell-integration check
// exists for, and returning empty output would look like a command that printed nothing.
var ErrNoCommandBoundaries = errors.New("session has not reported any command boundaries")

// SinceCommands returns the position where the last n command blocks begin.
//
// Anchored at the prompt, so a read from here includes the prompt and the echoed command line. That is
// what makes reading several commands useful: their outputs concatenated with nothing between them
// cannot be told apart.
//
// available reports how many command blocks are known when n exceeds them, so a caller can say how many
// there are rather than quietly returning fewer than asked for.
func (s *Session) SinceCommands(n int) (pos seq.Log, available int, err error) {
	s.boundariesMu.Lock()
	defer s.boundariesMu.Unlock()

	// Named at rather than seq, which would shadow the package naming the two spaces. internal/osc
	// counts in plain uint64, so the space is applied here: a boundary is a position in the log's
	// numbering, because the tracker is fed the rewritten bytes.
	at, available, ok := s.boundaries.SinceCommands(n)
	if ok {
		return seq.Log(at), available, nil
	}
	if available == 0 {
		return 0, 0, ErrNoCommandBoundaries
	}
	return 0, available, fmt.Errorf(
		"only %d command(s) are known for session %s", available, s.label)
}

// LastOutput returns the position where the most recent command's own output begins.
//
// Excludes the prompt and the echoed command line, unlike SinceCommands, which is the difference between
// a transcript and something a parser can read directly.
func (s *Session) LastOutput() (seq.Log, error) {
	s.boundariesMu.Lock()
	defer s.boundariesMu.Unlock()

	at, ok := s.boundaries.LastOutput()
	if !ok {
		return 0, ErrNoCommandBoundaries
	}
	return seq.Log(at), nil
}

// CommandRuns counts the commands the shell has reported starting.
//
// Exists so a waiter can tell "a command ran and finished" from "nothing has happened yet", which the
// current state alone cannot express: both look idle. Counted by the tracker, which sees every marker,
// because a command fast enough for its start and end to arrive in one chunk of output is never
// observably running.
func (s *Session) CommandRuns() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.command.Runs
}

// StateRuns counts every observable change to what the session says it is doing, from either source.
//
// Both are summed rather than tracked separately because a caller asking "has anything happened since I
// sent this" does not care which mechanism reported it, and an agent may well use both: a shell emitting
// OSC 133 while the program inside it reports its own state. Either moving is a start.
func (s *Session) StateRuns() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.command.Runs + s.reportRuns
}

// Metadata is what a session reports about itself.
type Metadata struct {
	Title string
	Cwd   osc.Cwd
	// Command is what the shell reported running, from OSC 133.
	Command osc.CommandState
	// Reported is what a program inside the session said about itself, which takes precedence over
	// Command when set.
	Reported Reported
}

// metaSub receives metadata changes.
//
// Buffered with a depth of one and coalescing: a client only ever needs the latest values, so a
// slow reader should see the newest rather than a backlog, and must never stall the output pump.
type metaSub struct {
	ch chan Metadata
}

// publishMetadata delivers a change to every subscriber, replacing any undelivered value.
func (s *Session) publishMetadata(m Metadata) {
	s.mu.Lock()
	subs := make([]*metaSub, 0, len(s.metaSubs))
	for sub := range s.metaSubs {
		subs = append(subs, sub)
	}
	s.mu.Unlock()

	for _, sub := range subs {
		// Drop a stale pending value before sending, so the receiver gets current state rather
		// than history it no longer cares about.
		select {
		case <-sub.ch:
		default:
		}
		select {
		case sub.ch <- m:
		default:
		}
	}
}

// subscribeMetadata registers for metadata changes and delivers current values immediately, so a
// newly attached client does not have to wait for the shell to report again.
func (s *Session) subscribeMetadata() *metaSub {
	sub := &metaSub{ch: make(chan Metadata, 1)}

	s.mu.Lock()
	s.metaSubs[sub] = struct{}{}
	current := Metadata{Title: s.title, Cwd: s.cwd, Command: s.command, Reported: s.reported}
	s.mu.Unlock()

	// Command is part of the seed, and the condition below accounts for it. A subscriber that arrives
	// while a command is already running would otherwise be told nothing about it until the shell
	// reported again, which for a long build is the whole time it matters.
	if current.Title != "" || current.Cwd.Path != "" || current.Command.Running ||
		current.Reported.State != "" {
		sub.ch <- current
	}
	return sub
}

// unsubscribeMetadata removes a subscriber.
func (s *Session) unsubscribeMetadata(sub *metaSub) {
	s.mu.Lock()
	delete(s.metaSubs, sub)
	s.mu.Unlock()
}

// Metadata returns the session's title and decoded directory.
func (s *Session) Metadata() (title string, cwd osc.Cwd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.title, s.cwd
}

// sessionFrame is one command frame on a session's stack.
type sessionFrame struct {
	// id is what the shell minted, and what its close names.
	id string
	// argv is the command line the shell reported, bounded and stripped by internal/osc.
	argv string
}

// announcedClient is one client that announced itself over this session's pty.
type announcedClient struct {
	// frame is the command frame that was open when the announcement arrived, and empty when none was.
	//
	// This is the collector: closing that frame discards the announcement, since the client was running
	// inside the command that returned. Empty means nothing can collect it, which is a parent whose shell
	// has no cm integration loaded.
	frame string
	// session is what the client said it attached to, and empty from one too old to say.
	//
	// Only a label. It was resolved against another host's server, so nothing here looks it up, and
	// Location is the one thing that reads it.
	session string
}

// maxSessionFrames bounds how deep a session's frame stack goes.
//
// Deep enough for an ssh chain nobody would type by hand, and shallow enough that a stream of frames cannot
// grow this without limit. A frame arriving past the bound is ignored, which keeps the outermost ones.
const maxSessionFrames = 16

// hostingState is what a parent's clients need to know about what is attached inside it.
//
// Two values rather than one because the two ways cm learns about a nested client carry different
// confidence, and the clients act differently on them. See publishHosting.
type hostingState struct {
	// Nested reports that something is attached inside this session, by either route.
	Nested bool
	// OnlyAnnounced reports that everything nested announced itself over the pty rather than telling the
	// server, so nothing guarantees a withdrawal will arrive.
	OnlyAnnounced bool
	// Count is how many clients are nested, by either route.
	//
	// Published because a client cannot otherwise tell a press that achieved something from one that went
	// nowhere. In a chain each press detaches one level, and the *aggregate* stays nested throughout, so a
	// client watching only Nested sees no change and counts a working press as unanswered. Measured before
	// this existed: four levels, three presses, and the third detached the outer window while a live client
	// was still nested, which is the failure the handover exists to prevent. See inputGate.nestedPresses.
	Count int
}

// hostingSub receives changes in whether a nested attachment is running inside this session.
//
// Buffered with a depth of one and coalescing, like metaSub: what a client needs is the current state,
// never the history of how it got there.
type hostingSub struct {
	ch chan hostingState
}

// hostingStateLocked describes what is nested inside this session. Requires s.mu.
//
// The distinction it carries is what a client needs to decide how far to trust the state. An attachment
// this server was *told* about ends when its stream does, so the withdrawal is guaranteed. An announced
// one is a byte sequence that arrived on the pty, and a dropped ssh sends no farewell, so the parent can
// be left believing a client is there. Both hand over the detach key, since a key that leaves the wrong
// session is the whole bug; only the RPC-known kind hands over the overlay's prefix as well, which leaves
// a stranded window able to detach itself. See the Hosting message in the proto.
func (s *Session) hostingStateLocked() hostingState {
	// Summed rather than counting keys, because attaching twice to one child is legal and each attachment
	// is a level a press can leave.
	count := len(s.announced)
	for _, n := range s.hosting {
		count += n
	}
	return hostingState{
		Nested:        len(s.hosting) > 0 || len(s.announced) > 0,
		OnlyAnnounced: len(s.hosting) == 0 && len(s.announced) > 0,
		Count:         count,
	}
}

// publishHosting delivers the current hosting state to every subscriber.
//
// Called with s.mu held, which is the difference from publishMetadata and is deliberate. This value is a
// level rather than a snapshot, and two nested attachments in one window transition independently: with
// the send outside the lock, a child ending and another starting can have their sends reordered and leave
// a client believing nothing is nested while an inner client is still reading the pty. That is the
// original bug back again, so the mutation and the send are kept in one critical section. Safe because a
// send here can never block: the channel is buffered and a stale value is dropped first.
func (s *Session) publishHosting(state hostingState) {
	for sub := range s.hostingSubs {
		select {
		case <-sub.ch:
		default:
		}
		select {
		case sub.ch <- state:
		default:
		}
	}
}

// subscribeHosting registers for hosting changes and seeds the current state.
//
// Seeded, and only when true, for the case a client reconnects to a session whose nested attachment
// outlived it: a server restart or a dropped stream leaves the inner `cm attach` running, since it holds
// the pty rather than the connection. Without the seed that window would come back holding a detach key
// the inner client believes it has. False is not seeded because it is the client's own default, and
// sending it would cost an event on every attach to say nothing.
func (s *Session) subscribeHosting() *hostingSub {
	sub := &hostingSub{ch: make(chan hostingState, 1)}

	s.mu.Lock()
	if s.hostingSubs == nil {
		s.hostingSubs = make(map[*hostingSub]struct{})
	}
	s.hostingSubs[sub] = struct{}{}
	state := s.hostingStateLocked()
	s.mu.Unlock()

	if state.Nested {
		sub.ch <- state
	}
	return sub
}

// unsubscribeHosting removes a subscriber.
func (s *Session) unsubscribeHosting(sub *hostingSub) {
	s.mu.Lock()
	delete(s.hostingSubs, sub)
	s.mu.Unlock()
}

// beginHosting records that a client attached to child is running inside this session's shell.
//
// From that point until endHosting, everything in this session's output stream is the child's:
// its OSC 7, OSC 2, and OSC 133 all travel through this pty because the nested client's stdout is
// this session's terminal. The bytes are indistinguishable from this shell's own, so cm cannot
// filter them, but it does not need to. This shell is blocked inside `cm attach` for the whole
// interval and reports nothing, so attribution can be suspended wholesale.
//
// Returns whether this session is now hosting anything, so the caller can log a transition rather
// than every attach.
func (s *Session) beginHosting(child string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.hostingStateLocked()
	s.hosting[child]++
	// Only a change is published, since a client acts on the state rather than on the count. Compared as a
	// value rather than keyed on the count reaching one, because an RPC-known child arriving alongside an
	// announced one changes what the clients may do with the prefix key without changing whether anything
	// is nested. Under the lock: see publishHosting for why the send belongs in this critical section.
	if after := s.hostingStateLocked(); after != before {
		s.publishHosting(after)
	}
}

// maxAnnouncedClients bounds how many announced clients one session tracks.
//
// An announcement is bytes in the output stream, so a session that prints one -- `cat` of a file holding
// one, most honestly -- registers a client that will never withdraw. The bound keeps that from growing
// without limit; what keeps the window usable is the escape on the detach key, three presses leaving a
// handover nobody is acting on. Both intercepted keys go over for an announced nesting as much as for one
// the server was told about, so there is no key held back to fall back on.
const maxAnnouncedClients = 8

// noteNesting applies one announcement from the output stream.
//
// The counterpart of beginHosting and endHosting for a client that could not tell the server: over an ssh
// there is no `CM_SESSION` to name a parent with, so the client says so in its own output and this is
// where the parent hears it. See osc.Nesting.
func (s *Session) noteNesting(n osc.Nesting) {
	s.mu.Lock()
	defer s.mu.Unlock()

	before := s.hostingStateLocked()
	switch {
	case n.Ended:
		delete(s.announced, n.ID)
	default:
		if prev, known := s.announced[n.ID]; known {
			// The same client again, which is what a reconnect looks like: a client re-announces after a
			// server restart, since the state was only ever in memory here. Idempotent by id for exactly
			// that reason.
			//
			// The session it names is taken again though, because a repeat is also how a client corrects
			// itself: it announces before its Open and again with the name the server gave, which for a pick
			// out of `cm tui` is the difference between "@a7k2m9x4" and "books". A switch arrives the same
			// way. The frame stays as it was, since the client has not moved within this session, and the
			// count has not changed, so nothing is published.
			if n.Session != "" && n.Session != prev.session {
				prev.session = n.Session
				s.announced[n.ID] = prev
			}
			return
		}
		if len(s.announced) >= maxAnnouncedClients {
			s.log.Warn("ignoring a nesting announcement, too many already", "session", s.label, "id", n.ID)
			return
		}
		if s.announced == nil {
			s.announced = make(map[string]announcedClient)
		}
		// Bound to the frame that is open, which is what makes this collectable: the client announcing itself
		// is running *inside* that command, so the command returning means the client is gone whether it said
		// so or not. Empty when no frame is open, which is a parent whose shell has no cm integration loaded;
		// such an announcement stands until the server restarts, and the escape on the detach key is what
		// covers that. See noteFrame.
		frame := ""
		if n := len(s.frames); n > 0 {
			frame = s.frames[n-1].id
		}
		s.announced[n.ID] = announcedClient{frame: frame, session: n.Session}
	}

	if after := s.hostingStateLocked(); after != before {
		s.log.Info("nesting announced over the pty",
			"session", s.label, "id", n.ID, "ended", n.Ended, "nested", after.Nested)
		s.publishHosting(after)
	}
}

// noteFrame applies one command frame from the output stream.
//
// A frame opening pushes; a frame closing pops it and everything above it, which is the rule that needs no
// timeout. A dropped ssh kills the remote shell without any close of its own, but the *local* shell survives
// and its prompt hook closes the frame the ssh ran in, so the frames above it go with it. Only the deepest
// frame can be stranded, and the next close one level out takes it.
//
// A close naming an id not on the stack does nothing, deliberately. Two shells write to this pty once an ssh
// is involved, and one of them may have started before cm was watching, so an unmatched close is ordinary
// rather than a sign of corruption.
func (s *Session) noteFrame(f osc.Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()

	before := s.hostingStateLocked()

	if !f.Ended {
		if len(s.frames) >= maxSessionFrames {
			s.log.Warn("ignoring a command frame, the stack is full",
				"session", s.label, "id", f.ID, "depth", len(s.frames))
			return
		}
		s.noteTypedLocked(f, len(s.frames) == 0)
		s.frames = append(s.frames, sessionFrame{id: f.ID, argv: f.Argv})
		s.bindResumeLocked(f.ID)
		s.bindGrantLocked(f.ID)
		return
	}

	// Before the lookup below, which gives up on an id not on the stack. A declaration keeps its frame's id
	// across a server restart, but the stack is rebuilt from retained output, and a frame opened long enough
	// ago has been trimmed out of it. Its close still means the program exited.
	s.dropFramedLocked(map[string]bool{f.ID: true})

	at := -1
	for i := len(s.frames) - 1; i >= 0; i-- {
		if s.frames[i].id == f.ID {
			at = i
			break
		}
	}
	if at < 0 {
		return
	}

	// Everything from the closed frame up is gone, and so is any client that announced itself inside one of
	// them. That is the collection this whole mechanism exists for.
	closed := make(map[string]bool, len(s.frames)-at)
	for _, fr := range s.frames[at:] {
		closed[fr.id] = true
	}
	s.frames = s.frames[:at]
	s.dropFramedLocked(closed)

	for id, a := range s.announced {
		if a.frame != "" && closed[a.frame] {
			delete(s.announced, id)
			s.log.Info("dropped a nesting announcement with the command it was made in",
				"session", s.label, "client", id, "frame", a.frame, "nested_session", a.session)
		}
	}

	if after := s.hostingStateLocked(); after != before {
		s.publishHosting(after)
	}
}

// Location returns the commands this session is currently inside, outermost first.
//
// The argv is what the shell reported and nothing is derived from it: cm does not know that one of these is
// an ssh, which is the same reason docs/ideas.md rejected a list of commands cm would treat as
// session-hosting. A consumer that launched the command knows what it means and can read the argv.
func (s *Session) Location() []LocationFrame {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.frames) == 0 && len(s.announced) == 0 {
		return nil
	}

	// An announced client sits after the frame it was bound to, which is the position the collector already
	// records. Interleaved here rather than emitted as a frame by the client that announced: a frame means a
	// shell said it ran this, and the collector's rule that closing one discards the frames above it holds
	// because those came from shells further in. See docs/ideas.md on a session's location for the rest of
	// why cm does not write frames of its own.
	byFrame := make(map[string][]LocationFrame, len(s.announced))
	for id, a := range s.announced {
		// Nothing to say about a client too old to name its session. It is still counted in
		// AnnouncedClients, which is what the detach handover runs on.
		if a.session == "" {
			continue
		}
		byFrame[a.frame] = append(byFrame[a.frame], LocationFrame{ID: id, Session: a.session})
	}
	// Map order is not an order. Sorted by what a reader sees first, then by the nonce, so two clients in one
	// frame come out the same way on every call: a location that reshuffles between two `cm list` runs looks
	// like the sessions moved.
	for _, entries := range byFrame {
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].Session != entries[j].Session {
				return entries[i].Session < entries[j].Session
			}
			return entries[i].ID < entries[j].ID
		})
	}

	out := make([]LocationFrame, 0, len(s.frames)+len(s.announced))
	for _, f := range s.frames {
		out = append(out, LocationFrame{ID: f.id, Argv: f.argv})
		out = append(out, byFrame[f.id]...)
	}
	// Bound to no frame, so there is no position to place them at, and innermost is the honest end: the
	// ordinary case is a parent whose shell has no cm integration, where there are no frames at all and this
	// is the whole location. See noteNesting on why that announcement cannot be collected.
	out = append(out, byFrame[""]...)
	return out
}

// LocationFrame is one entry of a session's location, as a caller outside this package sees it.
type LocationFrame struct {
	// ID is the frame's own identifier, which pairs an open with its close. An announced client's nonce
	// takes this place for the entry that describes it, since both are opaque and both identify the entry.
	ID string
	// Argv is the command line the shell reported. Empty on an entry that is a client rather than a command.
	Argv string
	// Session names what a nested client attached to, and is set only on such an entry.
	//
	// The entry a location gains that no shell could report: `cm tui` picks a session after the command line
	// is fixed, so the argv above this one says how the host was reached and nothing says which session was
	// chosen. Advisory, since the reference was resolved on another host.
	Session string
}

// endHosting records that a nested attachment to child has finished.
//
// The published title, directory, and command are left exactly as they were, which is the whole
// point: they are this session's last true values, since nothing it reported was ever overwritten.
// The baselines were kept current throughout, so the next thing this shell reports registers as a
// change while the child's final values do not.
func (s *Session) endHosting(child string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.hostingStateLocked()
	if n := s.hosting[child]; n > 1 {
		s.hosting[child] = n - 1
	} else {
		delete(s.hosting, child)
	}
	// The parent's clients take their detach key back here. Keyed on the state rather than on this child,
	// because two nested attachments in one window both hold the key: giving it back while the second is
	// still running would detach the window on the next press. An announced client still there keeps the
	// key handed over too, for the same reason.
	if after := s.hostingStateLocked(); after != before {
		s.publishHosting(after)
	}
}

// Hosting returns the sessions currently attached from inside this one, sorted.
//
// Sorted so a listing is stable between calls rather than following Go's map ordering, which would
// make `cm list` reorder the field on every invocation.
func (s *Session) Hosting() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.hosting) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.hosting))
	for name := range s.hosting {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// AnnouncedClients reports how many clients announced themselves inside this session over its pty.
//
// A count rather than the ids, because an announced id is a nonce belonging to a client on another host and
// names nothing a caller here could act on. Worth reporting even so: this is the one nesting state that can
// be stale, and a window that will not detach is what a stale one looks like from outside.
func (s *Session) AnnouncedClients() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.announced)
}

// CwdURI returns the directory exactly as the shell reported it, which for OSC 7 is a URI that
// keeps the host.
//
// Worth exposing alongside the decoded path: the host is what distinguishes a session that has
// ssh'd elsewhere, and a caller shown only a decoded path cannot tell.
func (s *Session) CwdURI() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cwdURI
}

// Done is closed when the session ends.
func (s *Session) Done() <-chan struct{} { return s.done }

// Ended reports whether the session is over and, if so, its exit code. A code of -1 means
// the shim became unreachable rather than the shell exiting.
func (s *Session) Ended() (bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ended, s.exitCode
}

// LastSeq returns the resume point: one past the last byte consumed from the shim.
func (s *Session) LastSeq() seq.Shim {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSeq
}

// ClientSeq returns the position clients have been served up to, in the numbering they see.
//
// Distinct from LastSeq, which counts the shim's bytes. The prompt rewrite lengthens output, so the
// two diverge, and an adopting server needs this one to position its client log. See resumePoints for
// why the pair is usually read together rather than one at a time.
func (s *Session) ClientSeq() seq.Log {
	return s.recent.Next()
}

// resumePoints returns both resume positions, for storing as a pair.
//
// The two count the same output in different numbering, so they are read here rather than by two calls
// from each caller that stores them.
//
// The read order is deliberate and cannot be replaced by a lock. The pump appends to the client log
// *before* it takes s.mu to advance lastSeq, so a chunk can be in the log while lastSeq does not yet
// account for it, and no lock available here closes that window.
//
// Reading lastSeq first is what makes the window harmless. It can only make the stored pair describe
// a client log that is at or ahead of what the shim position accounts for, so the next server
// resubscribes from slightly before where its log starts and re-delivers the overlap. Reading in the
// other order would let the shim position be ahead instead, so those bytes would never be requested
// while the log numbering already counted them, and a client resuming there would be served from a
// position whose bytes never arrive. Duplicated output is visible and recoverable; a silent hole in
// the middle of an escape sequence is the corruption this pair exists to prevent.
func (s *Session) resumePoints() (shimSeq seq.Shim, clientSeq seq.Log) {
	s.mu.Lock()
	shimSeq = s.lastSeq
	s.mu.Unlock()
	// Deliberately after s.mu is released: the log has its own lock, and attach takes s.mu before
	// touching the log, so acquiring them the other way round here would invert that order.
	return shimSeq, s.recent.Next()
}

// markAltScreenLeft flags every client that attached during a full-screen program for a repaint.
//
// Called when the model leaves the alternate screen. Only those clients: one attached beforehand already
// holds the main screen the session is returning to, and repainting it would be a visible flicker with
// nothing behind it.
func (s *Session) markAltScreenLeft() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cs := range s.clientSizes {
		if !cs.openedOnAlt {
			continue
		}
		// Cleared first, so a program that takes the alternate screen again later does not repaint this
		// client a second time: by then it has a main screen from the repaint this one triggers.
		cs.openedOnAlt = false
		if cs.repaint == nil {
			continue
		}
		// Non-blocking: the loop may be between selects, and a repaint already pending is the same repaint.
		select {
		case cs.repaint <- struct{}{}:
		default:
		}
	}
}

// repaintChan returns the channel this client is signalled on when it needs repainting, or nil.
func (s *Session) repaintChan(tok *attachToken) <-chan struct{} {
	if tok == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cs := s.clientSizes[tok]
	if cs == nil {
		return nil
	}
	return cs.repaint
}

// Clients reports how many clients are attached.
func (s *Session) Clients() int64 { return s.clients.Load() }

// AttachedClientInfo is one attached client, for reporting.
type AttachedClientInfo struct {
	PID        int32
	Version    string
	ReadOnly   bool
	AttachedAt time.Time
	// LastInputAt is when this client last sent typing, zero if it never has. See clientSize.lastInputAt
	// for why typing is the signal.
	LastInputAt time.Time
	// Active marks the client that typed most recently, which is the one someone is using. At most one
	// client per session has it, and none does when nothing has typed yet.
	//
	// Computed by the session rather than left to the caller, because deciding it needs every client's
	// timestamp at once and a caller holding only its own row cannot. A CLI comparing timestamps itself
	// would also have to re-derive the ties-go-to-nobody rule below.
	Active bool
	// Capabilities is what this client reported it can do, for reporting only. The zero Set from a client
	// that sent none, which is unknown rather than none.
	Capabilities capability.Set
	// ConfigPath is the config file the client resolved, empty when it did not say.
	ConfigPath string
}

// noteClientIdentity records what a client said about itself, for reporting only.
//
// Separate from attach rather than a parameter on it, because attach is called by paths that have no
// client to describe: a reservation, and the internal attachments the tests and `cm run` use. A no-op
// for an unknown token, which is what a detach racing the identity arriving looks like.
func (s *Session) noteClientIdentity(
	tok *attachToken, version string, pid int32, caps capability.Set,
) {
	if tok == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs := s.clientSizes[tok]; cs != nil {
		cs.version, cs.pid, cs.capabilities = version, pid, caps
	}
	// Restores the place this client held if its previous stream dropped rather than detaching. Done here
	// because this is the first point the pid is known and it is still ahead of sizeForAttach: doing it
	// afterwards would size the session once on the new order and again on the restored one.
	s.adoptOrderLocked(pid, tok)
}

// noteClientConfig records the config file a client resolved, for reporting only. Separate from
// noteClientIdentity because nothing but `cm doctor` reads it.
func (s *Session) noteClientConfig(tok *attachToken, path string) {
	if tok == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs := s.clientSizes[tok]; cs != nil {
		cs.configPath = path
	}
}

// rememberOrder records this client's attach order against its pid, so a reconnect keeps its place.
//
// Called only when a stream ended without a deliberate detach. See resumeOrders.
func (s *Session) rememberOrder(pid int32, tok *attachToken) {
	if pid == 0 || tok == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cs := s.clientSizes[tok]
	if cs == nil {
		return
	}
	if s.resumeOrders == nil {
		s.resumeOrders = make(map[int32]resumeState)
	}
	// Bounded, since an entry is consumed only if that client comes back, and a session whose clients keep
	// dropping without returning would otherwise accumulate one per process forever.
	if len(s.resumeOrders) >= maxResumeOrders {
		return
	}
	s.resumeOrders[pid] = resumeState{order: cs.order, lastInputAt: cs.lastInputAt}
}

// adoptOrderLocked gives a returning client the order it had before its stream dropped.
//
// Consumed rather than left, so one drop restores one place: a client that later detaches deliberately does
// not get the slot back a second time. Callers must hold mu.
func (s *Session) adoptOrderLocked(pid int32, tok *attachToken) {
	if pid == 0 {
		return
	}
	prev, ok := s.resumeOrders[pid]
	if !ok {
		return
	}
	delete(s.resumeOrders, pid)
	if cs := s.clientSizes[tok]; cs != nil {
		cs.order = prev.order
		cs.lastInputAt = prev.lastInputAt
	}
}

// noteClientInput records that this client sent typing, so it can be reported as the active one.
//
// Separate from claimLeadership, which is called on the same keystrokes, because the two answer
// different questions and must not be merged. Leadership is a *decision* about the pty's size, gated on
// the configured policy and refused to a follower. This is a *record* of who is being used, wanted under
// every policy. Folding this into claimLeadership would silently stop recording for anyone running
// resize_policy other than the default, since that function returns early for the other three.
//
// A no-op for an unknown token, which is a detach racing a keystroke that was already in flight.
func (s *Session) noteClientInput(tok *attachToken) {
	if tok == nil {
		return
	}
	s.mu.Lock()
	if cs := s.clientSizes[tok]; cs != nil {
		cs.lastInputAt = s.now()
	}
	s.mu.Unlock()
	// Typing is what moves the agent, as it is what names the window someone is using.
	s.syncLinks()
}

// AttachedClients describes the clients attached right now.
//
// Reservations are excluded: one is a client that has not attached yet and may never, and reporting it
// would say a session has a client watching it when nothing is. That distinction is the same one the
// query proxy had to learn, where counting a reservation as an attachment left a program's query
// unanswered. Sizing is the only thing that deliberately counts reservations.
//
// Ordered by attach order so repeated calls agree, since Go randomizes map iteration and a listing that
// reshuffles its own output on every call is hard to read and impossible to diff.
func (s *Session) AttachedClients() []AttachedClientInfo {
	s.mu.Lock()
	defer s.mu.Unlock()

	type entry struct {
		order uint64
		info  AttachedClientInfo
	}
	active := s.activeClientLocked()

	entries := make([]entry, 0, len(s.clientSizes))
	for tok, cs := range s.clientSizes {
		if !cs.attached {
			continue
		}
		entries = append(entries, entry{cs.order, AttachedClientInfo{
			PID:          cs.pid,
			Version:      cs.version,
			ReadOnly:     cs.readOnly,
			AttachedAt:   cs.attachedAt,
			LastInputAt:  cs.lastInputAt,
			Active:       active != nil && tok == active,
			Capabilities: cs.capabilities,
			ConfigPath:   cs.configPath,
		}})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].order < entries[j].order })

	out := make([]AttachedClientInfo, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.info)
	}
	return out
}

// activeClientLocked returns the attachment that typed most recently, or nil when none can be named.
//
// One definition, shared by the listing and by `cm clients upgrade --current`, so the mark a user sees
// and the client an upgrade acts on cannot disagree. Two copies of this comparison would be two chances
// to drift, and the drift would be invisible: the listing would star one window while the upgrade
// repainted another.
//
// Nil in three cases, and all three are deliberately not guesses. Nothing has typed yet, so no window
// has been used. Only reservations are present, which are clients that may never attach. Or two
// timestamps tie, which cannot happen from real keystrokes and means an injected clock that does not
// advance; picking one by map order would move the mark between identical calls.
//
// Followers are eligible only in the sense that they can never win: a read-only client's input is
// dropped before it reaches here, so its lastInputAt stays zero and it is skipped for that reason
// rather than by a readOnly test. Checking readOnly here as well would be a second rule to keep in step
// with the input path.
func (s *Session) activeClientLocked() *attachToken {
	var (
		best *attachToken
		when time.Time
		tied bool
	)
	for tok, cs := range s.clientSizes {
		if !cs.attached || cs.lastInputAt.IsZero() {
			continue
		}
		switch {
		case best == nil || cs.lastInputAt.After(when):
			best, when, tied = tok, cs.lastInputAt, false
		case cs.lastInputAt.Equal(when):
			tied = true
		}
	}
	if tied {
		return nil
	}
	return best
}

// ActiveClient describes the client someone is using, and whether one could be named.
//
// Exposed separately from AttachedClients because a caller asking about one client should not have to
// scan a list and re-apply the rule. The bool distinguishes "no active client" from a zero struct, which
// a client that has typed but reported no pid or version would otherwise be indistinguishable from.
func (s *Session) ActiveClient() (AttachedClientInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tok := s.activeClientLocked()
	if tok == nil {
		return AttachedClientInfo{}, false
	}
	cs := s.clientSizes[tok]
	return AttachedClientInfo{
		PID:         cs.pid,
		Version:     cs.version,
		ReadOnly:    cs.readOnly,
		AttachedAt:  cs.attachedAt,
		LastInputAt: cs.lastInputAt,
		Active:      true,
	}, true
}

// The answerer election used to live here: hasAnsweringClient, answererLocked, and isAnswerer, which
// together picked one attached client to answer terminal queries directly and dropped query replies from
// every other client.
//
// All three are gone, and the deletion is the point of the proxy design rather than a side effect. Electing
// an answerer has to be right in four separate situations, and each one was a bug in turn: a read-only
// follower elected, so nothing answered and the querying program hung; a reserved-but-not-yet-attached
// client elected, with the same result, in a window Service.Attach deliberately opens to resize before
// snapshotting; two attached clients both answering, so a single CSI c came back as
// "\x1b[?62;52;c\x1b[?62;52;c"; and across a server restart cm answering a query from the backlog that the
// reconnecting client then answered again from the log, which typed a git branch name into the prompt.
//
// cm is now the only writer of a reply to a pty. It answers what its terminal model can answer, and for a
// query only a real terminal can answer it asks one client and relays what comes back, matching the reply
// to the request. There is no election because there is nothing to elect: a client is a source cm consults,
// never an answerer. See internal/server/queryproxy.go, and docs/architecture.md for the comparison with
// tmux, which works this way and does not have this family of bug.

// EverWatched reports whether a client has attached in order to display this session.
//
// Monotonic, unlike the client count, and that is what makes it usable when a session ends: a client
// detaching as its shell exits is the normal shape of typing `exit` in a window, so the count is already
// zero by the time anything asks, while "was someone watching this" stays true.
//
// Counting attachments alone was too loose. `cm attach --no-attach` and `cm run` both open an attachment
// and immediately detach, purely to create the session, so every session looked watched -- and a `cm run`
// task was then forgotten along with the exit status that was its entire product.
//
// Keyed on whether the client wanted a screen repaint, which is what actually separates the two. A client
// painting a terminal needs the session's current screen; every caller that is only creating a session,
// streaming bytes, or following output sets NoRestore because a repaint would duplicate or corrupt what it
// is writing. So "asked to be shown the screen" means "there is a terminal displaying this".
func (s *Session) EverWatched() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watched
}

// noteWatched records that a client attached to display the session.
func (s *Session) noteWatched() {
	s.mu.Lock()
	s.watched = true
	s.mu.Unlock()
}

// attachToken identifies one attachment, so sizes and leadership can be tracked per client without
// the client having an identity of its own.
//
// The field is not decoration. Go may give every allocation of a zero-size type the same address, so
// an empty struct here made all tokens compare equal: the map held one entry no matter how many
// clients attached, and the first client owned sizing forever. Carrying the attach order gives each
// token a distinct address and doubles as useful identity in logs.
type attachToken struct {
	order uint64
	// images is what this client's terminal said about drawing images, in three states rather than two.
	//
	// Per attachment rather than per session, because it is a fact about one terminal: the same session is
	// legitimately watched by a kitty that can draw them and an ssh client that cannot. Default false is the
	// safe direction, and it is what a client predating the probe reports: the cost is an image a capable
	// terminal would have drawn, against a screen of base64 on one that would not. See probeGraphics in
	// internal/client and Open.terminal_kitty_graphics.
	// The third state is the one that bit: the answer arrives a round trip *after* Open, so "false" at any
	// moment early in an attachment means "not answered yet" rather than "cannot". Conflating them made cm
	// drop a graphics query from a program that ran in that window, which is any shell that draws an image
	// promptly, and images stopped appearing in a plain kitty session again.
	images imagesAnswer
}

// imagesAnswer is what a client has said about its terminal drawing images.
type imagesAnswer uint8

const (
	// imagesUnknown means nothing has been said yet. Sending images is unsafe, and a question only a drawing
	// terminal can answer is worth holding rather than dropping: the answer may be a millisecond away.
	imagesUnknown imagesAnswer = iota
	// imagesNo is a terminal that answered and cannot draw. Definite, so a question it could never answer is
	// dropped rather than held.
	imagesNo
	// imagesYes is a terminal that answered it can.
	imagesYes
)

// attachment is what a client gets from attaching.
type attachment struct {
	// token identifies this attachment for sizing purposes.
	token *attachToken
	// reader streams session output.
	reader *seqlog.Reader[seq.Log]
	// restore holds bytes reproducing the current screen, empty when resuming.
	restore []byte
	// pending is the unfinished sequence restore ends with, which a follower is sent in place of
	// restore. The stream starts partway through that sequence, so a follower given nothing would
	// receive its tail as text.
	pending []byte
	// first reports that this is the only attached client, so a program that tracks focus should
	// be told someone is watching again.
	first bool
	// evict is closed when something outside this client asks it to detach, which is what `cm detach`
	// does. The attach loop selects on it and returns as though the user had pressed the detach key.
	//
	// A channel rather than a flag, because the loop it has to reach is blocked in a select waiting on
	// output that a quiet session may not produce for hours. A flag would only be noticed on the next
	// byte, so detaching an idle session would appear to hang.
	evict chan struct{}
	// queries carries questions cm needs this client's terminal to answer, such as the background colour
	// or the clipboard. The attach loop forwards them to the client, which writes them to its terminal.
	//
	// Separate from the output stream because these are addressed to one client rather than to everything
	// watching the session. Sending a question through the session's output would ask every attached
	// terminal, and each would answer, which is the duplicate-reply bug again; it would also write into
	// the session's scrollback a question the shell never asked.
	queries chan []byte
	// released is set by the first detach of this attachment, which is the only one that does anything.
	//
	// Two can happen: the attach loop's own on the way out, and dropInstance's when the client returned on
	// another stream. The second exists because the first may never come: a loop blocked sending to a
	// stream whose far end died waits for the connection to fail, which takes as long as TCP does. The
	// loop reads this when woken by evict, to leave without sending a Detached to a client that is gone.
	released *atomic.Bool
}

// reserveClient registers a client for sizing before it has attached, returning its token.
//
// This exists so the caller can settle the session's size *before* the screen is serialized. The
// sizing policy needs a token to decide with, and the token used to come only from attach, which
// forced the resize to happen after the snapshot and reintroduced a bug that had already been fixed
// once: a screen serialized at the old width, and a shell redraw generated after those bytes were
// taken. See Service.Attach for the two symptoms.
//
// The reservation is discarded by detach along with everything else keyed by the token, so a caller
// that reserves and then fails to attach leaves nothing behind as long as it releases it.
func (s *Session) reserveClient() *attachToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reserveClientLocked()
}

// reserveClientLocked allocates the token and its size entry.
//
// Split out because attach also needs it while already holding mu, and the ordering of the counter
// and the map entry must be identical on both paths.
func (s *Session) reserveClientLocked() *attachToken {
	s.attachOrder++
	token := &attachToken{order: s.attachOrder}
	s.clientSizes[token] = &clientSize{order: s.attachOrder}
	return token
}

// releaseClient drops a reservation that never became an attachment.
//
// Without it a client whose attach failed between reserving and attaching would leave a size entry
// behind, and under ResizeLeader that entry is enough to hold sizing: the session would keep sizing
// itself to a window that no longer exists.
//
// Deliberately not releaseClientSize, which is the detach path and recomputes the session's size so
// it can grow once a constraint leaves. Nothing is ever displayed for a reservation that failed, so
// there is no size to give back: resizing the pty here would make the shell redraw for a client that
// never arrived, and under ResizeSmallest it would resize the session twice for one failed attach.
func (s *Session) releaseClient(tok *attachToken) {
	s.mu.Lock()
	forwards := s.takeClientForwardsLocked(tok)
	delete(s.clientSizes, tok)
	if s.leader == tok {
		s.leader = nil
	}
	s.mu.Unlock()
	s.syncLinks()
	removeForwards(s.log, forwards)
}

// attach registers a subscriber and returns it along with the sequence number its stream
// begins at.
//
// tok is a token from reserveClient, so the caller can size the session before the screen is taken.
// Passing nil allocates one here, which is what a caller with no sizing to do wants.
//
// The caller gets restore bytes and a starting sequence under one lock, so no output can
// slip between snapshotting the screen and subscribing. Getting that wrong would show a
// client a screen that is either missing bytes or replaying them twice.
func (s *Session) attach(resumeFrom *seq.Log, tok *attachToken) (attachment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ended {
		return attachment{}, ErrSessionGone
	}

	// A resuming client already has the session on screen and wants only the bytes it
	// missed. A fresh client needs the screen rebuilt: from serialized terminal state when
	// there is a model, and otherwise from whatever recent output is retained, which is
	// worse but still better than a blank screen.
	from := s.recent.Oldest()
	var restore []byte

	if resumeFrom != nil {
		from = *resumeFrom
	} else if s.term != nil {
		// The screen and the position it corresponds to are read together, under termMu, so the pump
		// cannot advance the model between the two.
		//
		// Taken while holding mu, which is the only permitted order. feedTerminal deliberately drops
		// mu before acquiring termMu so this cannot deadlock against it.
		s.termMu.Lock()
		b, err := s.term.Restore()
		// Read inside the same critical section as the screen, so the images and the screen they sit on
		// describe one instant. A placement read after the pump advanced the model would name a row the
		// restored screen does not have.
		placements, placeErr := s.term.Placements()
		// The sequence the model has started and not finished, read in the same critical section as the
		// screen because the next chunk would finish it. See the end of the restore below.
		pending, pendErr := s.term.Continuation()
		modelEnd := s.modelSeq
		s.termMu.Unlock()
		if err != nil {
			return attachment{}, fmt.Errorf("serializing terminal state: %w", err)
		}

		// Screen, then transmissions, then placements, in that order, and every step of it is load
		// bearing.
		//
		// Both image halves go *after* the screen because the screen begins by clearing and `ESC [ 2J`
		// discards the stored image itself, not merely the placements on the cells it erases. Measured
		// against libghostty: transmit, ED, place leaves zero placements, while ED, transmit, place
		// leaves the image on screen, and a bare cursor move between them is harmless. So a transmission
		// sent ahead of the screen is one the placements can no longer name, which reached a user as an
		// image that never appeared on a second client while every byte of it arrived.
		//
		// Transmissions before placements because a placement names an image by id, and one the terminal
		// has not received draws nothing.
		//
		// The transmissions are a=t, store without displaying, so they draw nothing by themselves and it
		// does not matter where the cursor is when they land. That is what stopped a restored image
		// appearing on top of a full-screen program. See graphics.PlaceCommands.
		//
		// The payloads are the ones the program sent, replayed verbatim, so this costs what the original
		// transmission cost. Rebuilding them from libghostty's storage instead would mean re-encoding
		// decoded pixels, measured at 90x the inbound size, 11815084 bytes against 217378 for one
		// screenshot.
		//
		// Every command is forced to q=2 by the store, so a re-transmission generates no response. That
		// is what keeps this off the reply path: an image cm sends asks the terminal nothing, so nothing
		// comes back to be mistaken for an answer to a question cm never asked.
		// Images only for a terminal that said it can draw them. Both halves are withheld together: a
		// placement whose image was not sent draws nothing, and a transmission with no placement is
		// megabytes of payload for no picture, which is what reached a mobile ssh client as text.
		//
		// tok is nil for a caller that reserved nothing, which no client does: the service always reserves
		// before attaching. Treated as "did not say yes" for the same reason the field defaults false.
		drawsImages := tok != nil && tok.images == imagesYes
		// The program status records first, as reports the client's terminal can keep. The restore is the
		// screen re-serialized rather than the bytes that drew it, so it carries no OSC 7501: kitty showed
		// none of a session's records after an attach, and kept the previous session's after a `cm switch`,
		// which reattaches in the same terminal and resets nothing. See progstatus.Records.Restore.
		//
		// Ahead of the screen, which nothing in it disturbs, rather than between the screen and the
		// unfinished sequence: there it split a program's bytes, a title the screen ends with and the SGR
		// it had begun, which TestClientTerminalReceivesTheProgramsBytesIntact holds to be contiguous.
		//
		// Read under mu, which attach holds, and possibly a chunk ahead of the screen, since the pump applies
		// a chunk's reports before feeding the model. The stream then delivers that chunk's reports again,
		// which changes nothing: a report replaces its record, and the chunk ends on the same records.
		restore = append(s.records.Restore(), b...)
		if drawsImages {
			restore = append(restore, s.graphicsRestore()...)
		}
		// A failure to read placements costs the images on this restore and nothing else, so it is logged
		// rather than failing the attach: a client with a correct screen and no pictures is far better
		// than a client that cannot attach.
		if placeErr != nil {
			s.log.Warn("reading image placements for a restore failed, images will be missing",
				"session", s.label, "error", placeErr)
		} else if drawsImages {
			// mu is already held by attach, so the field is read directly.
			restore = append(restore, graphics.PlaceCommands(placements, s.gfxCellHeight)...)
		}

		// The unfinished sequence last, after the images, because the stream that follows completes it:
		// anything cm wrote between the two would land inside it. A program that wrote `ESC [ 38:2:1` and
		// paused left an attaching client printing `:2:3m`, since the screen cannot express a half-parsed
		// sequence and the stream starts after it.
		//
		// From libghostty rather than from a tracker of cm's own, which this replaced. ansi.Tracker gave up
		// on a string control after 4096 bytes and knew nothing of UTF-8, so an OSC 52 clipboard write, a
		// sixel DCS, a split character, or ESC restarting a CSI all read as finished and reached the client
		// as text. It also counted bytes to rewind the stream by, which is wrong in a way the model's own
		// answer is not: a control inside a CSI has already taken effect, so libghostty continues
		// `ESC [ 3 LF 1` as `ESC [ 31` rather than replaying the line feed.
		//
		// A failure costs the sequence and nothing else, which is what every attach cost before this. The
		// one expected failure is a sequence past vt.MaxContinuation, which the model stops tracking.
		if pendErr != nil {
			s.log.Warn("reading the model's unfinished sequence failed, an attaching client may print part of it",
				"session", s.label, "error", pendErr)
			pending = nil
		}
		restore = append(restore, pending...)

		// State is replayed, so streaming starts where the replayed screen ends rather than repeating
		// history the snapshot already covers.
		//
		// Where the *model* ended, not the log's end, and the difference is output rather than
		// duplication. The pump wakes clients before feeding the model, so the log can be ahead of the
		// screen just serialized; starting at the log's end would skip exactly that gap, and the
		// client would never see those bytes from anywhere. Starting at the model's end replays them,
		// which is correct because the snapshot does not contain them.
		//
		// Exactly there, not backed off to the start of an unfinished sequence: the restore above ends
		// with that sequence, so the stream picks up with the bytes that complete it.
		//
		// Both are positions in the log's numbering, not lastSeq's. lastSeq counts the shim's bytes
		// while the log numbers the rewritten ones, and prompt rewriting makes those differ by however
		// much it added. Using lastSeq here starts the stream at an offset inside an escape sequence,
		// which slices the ESC off and leaves a cursor move rendering as literal text beside the
		// prompt.
		from = modelEnd
		att := s.newAttachmentLocked(from, restore, tok)
		att.pending = pending
		return att, nil
	}

	return s.newAttachmentLocked(from, restore, tok), nil
}

// SubscribeOutput follows the session's output from its current position.
//
// Distinct from attaching, which also registers a client for sizing, counts toward the session's client
// total, and can restore a screen. A caller that only wants to observe bytes -- a match wait, and later a
// watch -- must do none of those: registering as a client would make a wait for output change which
// terminal owns the session's size, and would report a session as attached when nothing is watching it.
//
// From the current end rather than from the oldest retained byte, because a wait asks about what happens
// next. Starting from history would satisfy a wait for text the session printed before the caller asked,
// which is the same mistake as a wait satisfied by the state a session was already in.
func (s *Session) SubscribeOutput() *seqlog.Reader[seq.Log] {
	_, next := s.recent.Bounds()
	return s.recent.Subscribe(next)
}

// newAttachmentLocked builds an attachment and registers it for sizing.
//
// One place rather than at each return, because there are two paths out of attach and the earlier
// version registered on only one of them, so a client restored from disk had no size entry and could
// never own sizing.
// tok is the reservation from reserveClient when the caller made one, so the size entry it already
// holds is kept rather than replaced: replacing it would discard the size the session was just resized
// to and, under ResizeLeader, the leadership that went with it.
func (s *Session) newAttachmentLocked(from seq.Log, restore []byte, tok *attachToken) attachment {
	token := tok
	if token == nil {
		token = s.reserveClientLocked()
	}

	// Marked attached only now, which is what makes this client eligible to answer a terminal query.
	// Until this point it is a reservation holding a size, with no stream to receive a query on and no
	// input channel to reply from, and electing one leaves a query answered by nobody. Set here rather
	// than in attach because both paths out of attach come through this function, which is the same
	// reason the size entry is registered here.
	if cs := s.clientSizes[token]; cs != nil {
		cs.attached = true
		// Stamped here for the same reason attached is: this is the moment the attachment becomes live,
		// and both paths out of attach come through here. Reported only.
		cs.attachedAt = s.now()
		// Whether this client is starting out with no main-screen content, for the same reason: both paths
		// come through here, and the first attempt set it in attach's snapshot branch only, which the
		// resume path and the stored-restore path both skip.
		//
		// A client attaching while a full-screen program runs gets a blob describing the alternate screen,
		// and nothing describes the main one, because libghostty serializes the active screen and offers no
		// way to reach the other. So its terminal's main screen holds whatever that window held before, and
		// the ?1049l the program sends on the way out pops it onto that. See markAltScreenLeft.
		if s.term != nil {
			if onAlt, err := s.term.OnAltScreen(); err == nil && onAlt {
				cs.openedOnAlt = true
			}
		}
	}

	evict := make(chan struct{})
	// Lazily created, so a Session built field by field rather than through newSession still attaches.
	// Several tests construct one to hold an exact intermediate state, and a nil map here panics only on
	// attach, which is a long way from the missing line that caused it.
	if s.evicts == nil {
		s.evicts = make(map[*attachToken]chan struct{})
	}
	s.evicts[token] = evict

	// Buffered, so markAltScreenLeft never blocks on a client that is between selects, and depth one
	// because two pending repaints are the same repaint.
	repaint := make(chan struct{}, 1)
	if cs := s.clientSizes[token]; cs != nil {
		cs.repaint = repaint
	}

	// The channel carrying questions cm needs this client to answer. Buffered so the output pump is never
	// blocked behind a client's socket: a full buffer costs one unanswered query, where blocking would
	// stall every session's output behind the slowest terminal.
	queries := make(chan []byte, 8)
	if s.queries == nil {
		s.queries = make(map[*attachToken]chan []byte)
	}
	s.queries[token] = queries

	att := attachment{
		token:    token,
		reader:   s.recent.Subscribe(from),
		restore:  restore,
		first:    s.clients.Add(1) == 1,
		evict:    evict,
		queries:  queries,
		released: new(atomic.Bool),
	}
	if s.attachments == nil {
		s.attachments = make(map[*attachToken]attachment)
	}
	s.attachments[token] = att
	return att
}

// markReadOnly records that an attachment is a follower, so it is not mistaken for a client that
// can answer a terminal query.
//
// Separate from registerClientSize, which learns the same flag, and the reason has changed: that used to
// be skipped entirely for a resuming client, so a read-only follower that reconnected was never recorded
// as one and looked like an answerer, leaving a querying program waiting forever. A resume now registers
// its size too, so the flag arrives by both routes. This one stays because of *when* it runs: immediately
// after reserving, before sizing and before any output is pumped, so nothing can elect a follower as an
// answerer in between.
func (s *Session) markReadOnly(tok *attachToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs := s.clientSizes[tok]; cs != nil {
		cs.readOnly = true
	}
}

// registerClientSize records what one client says its terminal is, and reports whether the session
// should now resize to it.
//
// Returning a decision rather than resizing directly keeps the policy in one place and leaves the
// RPC layer to do the call, which is where the context and error handling belong.
func (s *Session) registerClientSize(
	tok *attachToken, rows, cols, xpixel, ypixel uint16, readOnly bool,
) (wantRows, wantCols, wantX, wantY uint16, resize bool) {
	return s.registerSize(tok, rows, cols, xpixel, ypixel, readOnly, false)
}

// registerResumedClientSize is registerClientSize for a client that is coming back rather than
// arriving: an upgrade that re-exec'd in place, or a reconnect after the server went away.
//
// It records the size and declines to *acquire* sizing the window did not already hold. The size still
// has to be recorded, because registerSize is the only writer of it and a client left at 0x0 reads as
// "has not reported one" to every policy. But a session can legitimately be sitting at a size no
// attached client asked for: releaseClientSize leaves leadership unclaimed when the leader detaches
// rather than transferring it, precisely so a window nobody touched is not reflowed. An upgrade is not a
// touch, so it must not be what finally applies that pending change.
//
// Reported as "terminals sometimes resize after an upgrade", on a session that had had several clients
// and had one left. Introduced by the fix for the 0x0 entry, which called this path unconditionally and
// let a resume claim leadership.
//
// A separate entry point rather than a bool argument, because the call site reads better for it and the
// existing callers do not have to grow a parameter that means nothing to them.
func (s *Session) registerResumedClientSize(
	tok *attachToken, rows, cols, xpixel, ypixel uint16, readOnly bool,
) (wantRows, wantCols, wantX, wantY uint16, resize bool) {
	return s.registerSize(tok, rows, cols, xpixel, ypixel, readOnly, true)
}

func (s *Session) registerSize(
	tok *attachToken, rows, cols, xpixel, ypixel uint16, readOnly, resuming bool,
) (wantRows, wantCols, wantX, wantY uint16, resize bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cs := s.clientSizes[tok]
	if cs == nil {
		// Detached already, so it has no say.
		return 0, 0, 0, 0, false
	}
	cs.rows, cs.cols, cs.xpixel, cs.ypixel = rows, cols, xpixel, ypixel
	cs.readOnly = readOnly

	if readOnly || rows == 0 || cols == 0 {
		return 0, 0, 0, 0, false
	}

	policy := s.resizePolicy
	if policy == "" {
		policy = ResizeLeader
	}

	switch policy {
	case ResizeLastAttach:
		// The newest attach wins, which is what a single-client setup wants and what cm did before
		// this was configurable.
		//
		// A resume is not a new attach. It is the same window returning, so it does not take sizing off
		// whichever window holds it, and with one client there is nothing to take.
		if resuming {
			return 0, 0, 0, 0, false
		}
		return rows, cols, xpixel, ypixel, true

	case ResizeFirstAttach:
		// Only the earliest remaining client sizes the session.
		if s.earliestLocked() != tok {
			return 0, 0, 0, 0, false
		}
		return rows, cols, xpixel, ypixel, true

	case ResizeSmallest:
		r, c, ok := s.smallestLocked()
		return r, c, xpixel, ypixel, ok

	default: // ResizeLeader
		// A returning window takes no leadership it did not have. The session may be holding a size its
		// departed leader set, waiting for somebody to type, and an upgrade must not be the thing that
		// finally reflows it. See registerResumedClientSize.
		//
		// If this window somehow still holds leadership, its own size is what the session should be, so
		// reapplying it is right rather than surprising. detach clears the token, so this is defensive.
		if resuming {
			if s.leader == tok {
				return rows, cols, xpixel, ypixel, true
			}
			return 0, 0, 0, 0, false
		}
		// Leadership belongs to the window most recently used, when that is knowable.
		//
		// It became knowable only when lastInputAt started surviving a dropped stream: before that a
		// returning client had never typed as far as the server knew. See resumeState.
		//
		// The rule this replaces was "an attaching client claims sizing whenever nothing else holds it",
		// which is right for the first window on a session and wrong after every client dropped at once. A
		// server restart does exactly that: each reconnects, the first one in took leadership and the
		// session's size with it, and reconnect order says nothing about which window anybody was using.
		// Observed as a session coming back at the second window's size after a restart.
		//
		// What this does *not* promise is that no intermediate resize happens. When clients reconnect one at
		// a time, the first one back is the only window attached and is legitimately the most recently used
		// one at that moment, so it takes leadership; the window that was really in use takes it back when it
		// returns. Avoiding that flicker would mean waiting for reconnects to settle, which is a timer and a
		// guess at how long. The end state is what is guaranteed.
		if used := s.activeClientLocked(); used != nil {
			if used != tok {
				return 0, 0, 0, 0, false
			}
			s.leader = tok
			return rows, cols, xpixel, ypixel, true
		}
		// Nobody has typed anywhere, so there is no window in use to defer to and the old rule stands: claim
		// only when leadership is unheld, or the window someone is working in would lose it to a new one.
		if s.leader == nil || s.clientSizes[s.leader] == nil {
			s.leader = tok
			return rows, cols, xpixel, ypixel, true
		}
		if s.leader != tok {
			return 0, 0, 0, 0, false
		}
		return rows, cols, xpixel, ypixel, true
	}
}

// claimLeadership records that a client typed, and reports its size when leadership moved.
//
// Only meaningful under ResizeLeader; the other policies ignore typing entirely.
func (s *Session) claimLeadership(tok *attachToken) (rows, cols, xpixel, ypixel uint16, resize bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	policy := s.resizePolicy
	if policy == "" {
		policy = ResizeLeader
	}
	if policy != ResizeLeader {
		return 0, 0, 0, 0, false
	}

	cs := s.clientSizes[tok]
	if cs == nil || cs.readOnly {
		// A follower never becomes leader, whatever it sends.
		return 0, 0, 0, 0, false
	}
	if s.leader == tok {
		return 0, 0, 0, 0, false
	}

	s.leader = tok
	if cs.rows == 0 || cs.cols == 0 {
		// Typed before reporting a size, so there is nothing to resize to yet.
		return 0, 0, 0, 0, false
	}
	return cs.rows, cs.cols, cs.xpixel, cs.ypixel, true
}

// earliestLocked returns the attachment with the lowest order that can own sizing.
func (s *Session) earliestLocked() *attachToken {
	var (
		best  *attachToken
		order uint64
	)
	for tok, cs := range s.clientSizes {
		if cs.readOnly {
			continue
		}
		if best == nil || cs.order < order {
			best, order = tok, cs.order
		}
	}
	return best
}

// smallestLocked returns the largest size that fits every client that has reported one.
func (s *Session) smallestLocked() (rows, cols uint16, ok bool) {
	for _, cs := range s.clientSizes {
		if cs.readOnly || cs.rows == 0 || cs.cols == 0 {
			continue
		}
		if !ok {
			rows, cols, ok = cs.rows, cs.cols, true
			continue
		}
		rows = min(rows, cs.rows)
		cols = min(cols, cs.cols)
	}
	return rows, cols, ok
}

// releaseClientSize forgets a detached client, and reports a size to fall back to when its departure
// changes who owns sizing.
func (s *Session) releaseClientSize(tok *attachToken) (rows, cols, xpixel, ypixel uint16, resize bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.clientSizes, tok)
	wasLeader := s.leader == tok
	if wasLeader {
		// Unclaimed rather than transferred. The session keeps its current size until someone types,
		// because reflowing a window nobody touched is exactly the surprise this avoids.
		s.leader = nil
	}

	policy := s.resizePolicy
	if policy == "" {
		policy = ResizeLeader
	}

	switch policy {
	case ResizeSmallest:
		// One fewer constraint, so the session may be able to grow.
		r, c, ok := s.smallestLocked()
		return r, c, 0, 0, ok
	case ResizeFirstAttach:
		// Sizing moves to whoever is now earliest.
		next := s.earliestLocked()
		if next == nil {
			return 0, 0, 0, 0, false
		}
		cs := s.clientSizes[next]
		if cs.rows == 0 || cs.cols == 0 {
			return 0, 0, 0, 0, false
		}
		return cs.rows, cs.cols, cs.xpixel, cs.ypixel, true
	default:
		return 0, 0, 0, 0, false
	}
}

// SetResizePolicy sets which client owns the session's size.
func (s *Session) SetResizePolicy(p ResizePolicy) {
	s.mu.Lock()
	s.resizePolicy = p
	s.mu.Unlock()
}

// cellSize converts a window's pixel size into one cell's, which is what the terminal model wants.
//
// Zero for either axis when the client reported no pixel size, since a client is not obliged to: only a
// terminal knows its cell metrics, and cm has to work without them. Integer division matches what a
// terminal does, and the remainder is the padding a window carries when its size is not a whole number
// of cells.
func cellSize(rows, cols, xpixel, ypixel uint32) (cellWidth, cellHeight uint16) {
	if cols > 0 && xpixel > 0 {
		cellWidth = uint16(xpixel / cols)
	}
	if rows > 0 && ypixel > 0 {
		cellHeight = uint16(ypixel / rows)
	}
	return cellWidth, cellHeight
}

// EvictClients asks every attached client to detach, returning how many were asked.
//
// The session keeps running. That is the whole point: this is a detach rather than a kill, so the attach
// loop treats an eviction exactly as it treats the detach key.
//
// Counted rather than reported as a bool because a session can hold several clients, and a caller
// clearing a session wants to know whether one window or four just let go. Zero is a normal answer: a
// session with nothing attached is already in the requested state.
//
// Idempotent. A second call while the first eviction is still in flight finds the channel already
// closed and skips it, so a retry cannot panic on a double close.
func (s *Session) EvictClients() int {
	asked, _ := s.evictClients(false, "", false, "")
	return asked
}

// EvictClientPID asks the clients a process holds to detach, and reports how many other clients remain.
//
// For a window that was closed: its client is the one to let go, and whether any other remains decides
// whether the session is still being shown somewhere. A client already asked to leave is not counted as
// remaining, so a close racing another eviction does not read the session as still shown. A pid that holds
// no client, because the closed window's client has already gone, asks nobody and counts every client.
func (s *Session) EvictClientPID(pid int32) (asked, remaining int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for tok, ch := range s.evicts {
		select {
		case <-ch:
			continue
		default:
		}
		if cs := s.clientSizes[tok]; cs != nil && cs.pid == pid {
			close(ch)
			asked++
			continue
		}
		remaining++
	}
	return asked, remaining
}

// noteClientInstance records which client process holds this attachment. See clientSize.instance.
func (s *Session) noteClientInstance(tok *attachToken, instance string) {
	if tok == nil || instance == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs := s.clientSizes[tok]; cs != nil {
		cs.instance = instance
	}
}

// dropInstance ends every attachment the named client process holds here, and reports how many.
//
// Called when that process opens another. A process holds one attachment at a time, so any other carrying
// its instance is a stream whose far end died without this server hearing: sshd without ClientAlive keeps
// a dead connection's `cm server proxy` running, and with it the stream, the client count, the forwarded
// sockets that are removed only on detach, and any leadership. Observed after a laptop slept for 1h13m: four
// attachments for one client, all listed as attached, and a forwarded socket file in /tmp for each.
func (s *Session) dropInstance(instance string) int {
	if instance == "" {
		return 0
	}
	s.mu.Lock()
	var found []attachment
	for tok, att := range s.attachments {
		if cs := s.clientSizes[tok]; cs != nil && cs.instance == instance {
			found = append(found, att)
		}
	}
	s.mu.Unlock()

	for _, att := range found {
		s.dropAttachment(att)
	}
	return len(found)
}

// dropAttachment ends an attachment whose client is gone, from outside its stream.
//
// Detached here rather than left to the attachment's own loop, which may be blocked sending to that stream
// until the connection fails, which takes as long as TCP does. The loop is woken all the same, and leaves
// without a word on finding the attachment released. A no-op for one already detached.
func (s *Session) dropAttachment(att attachment) {
	s.mu.Lock()
	var pid int32
	if cs := s.clientSizes[att.token]; cs != nil {
		pid = cs.pid
	}
	s.mu.Unlock()
	// The client did not leave on purpose, so if it returns it keeps its place in the attach order, as it
	// would after a stream that ended the ordinary way.
	s.rememberOrder(pid, att.token)
	if s.detach(att) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		s.ReportFocus(ctx, false)
		cancel()
	}
	// After the detach, which took the channel out of evicts, so nothing else can close it now.
	s.mu.Lock()
	select {
	case <-att.evict:
	default:
		close(att.evict)
	}
	s.mu.Unlock()
}

// UpgradeClients asks attached clients to re-exec and come back, returning how many were asked and how
// many were left alone for already running current.
//
// Unlike EvictClients this preserves the attachment: the client is expected to replace itself with the
// newest binary and reattach from where it left off, which it already knows how to do because that is
// what it does across a server restart.
//
// current is the build to compare against, and a client already running it is skipped unless force is
// set. That keeps the command idempotent: running it twice after one upgrade does not make every window
// repaint for nothing. A client that reported no version is never skipped, since an unknown build is
// more likely to be old than current.
//
// activeOnly upgrades just the client someone is using, leaving every other window attached to the same
// session alone. Zero asked when no active client can be named, rather than upgrading all of them.
func (s *Session) UpgradeClients(force bool, current string, activeOnly bool) (asked, alreadyCurrent int) {
	return s.evictClients(true, map[bool]string{true: "", false: current}[force], activeOnly, "")
}

// SwitchClients asks clients to come back attached to another session, named by ref.
//
// The same in-place replacement an upgrade uses, which is what keeps the window from resetting: the
// client execs over itself without restoring the terminal, so the screen goes straight from one session
// to the other. Zero asked when activeOnly is set and no client can be named as the active one.
// ClientsLacking counts the clients a switch would ask that do not report need: the one in use with
// activeOnly, every one without. A client that reports nothing counts, since what it cannot say it does is
// what a client from before the capability does.
func (s *Session) ClientsLacking(activeOnly bool, need capability.Name) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var only *attachToken
	if activeOnly {
		if only = s.activeClientLocked(); only == nil {
			return 0
		}
	}
	n := 0
	for tok := range s.evicts {
		if only != nil && tok != only {
			continue
		}
		if cs := s.clientSizes[tok]; cs == nil || cs.capabilities.Supports(need) != capability.Present {
			n++
		}
	}
	return n
}

func (s *Session) SwitchClients(ref string, activeOnly bool) (asked int) {
	asked, _ = s.evictClients(true, "", activeOnly, ref)
	return asked
}

// evictClients closes each client's eviction channel, optionally marking the request as an upgrade.
//
// Shared by both callers so the bookkeeping cannot drift: the upgrade flag has to be recorded before the
// channel is closed, since closing it is what wakes the streaming loop that reads the flag.
//
// skipVersion names a build to leave alone, or is empty to ask everyone. Only the upgrade path passes
// one; a detach applies to every client regardless of what it is running.
//
// activeOnly restricts the eviction to the client someone is using. With no active client to name,
// nothing is asked and nothing is skipped: the caller asked for one specific window and cm does not know
// which it is, so acting on all of them would be the opposite of the request.
func (s *Session) evictClients(
	upgrade bool, skipVersion string, activeOnly bool, switchTo string,
) (asked, skipped int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var only *attachToken
	if activeOnly {
		only = s.activeClientLocked()
		if only == nil {
			return 0, 0
		}
	}

	for tok, ch := range s.evicts {
		if only != nil && tok != only {
			// Not counted as skipped. That count means "left alone for already being current" and is
			// reported as such, so folding in the clients this flag was never going to touch would tell a
			// caller that windows were up to date when nothing looked at their version.
			continue
		}
		if skipVersion != "" {
			// Compared against what the client reported. An empty version is never skipped: a client too
			// old to say is more likely to be an old build than a current one, and asking it costs a
			// repaint while wrongly skipping it leaves the stale client in place, which is the failure
			// this command exists to fix.
			if cs := s.clientSizes[tok]; cs != nil && cs.version == skipVersion {
				skipped++
				continue
			}
		}
		select {
		case <-ch:
			// Already evicted and not yet torn down, so it is not asked twice and not counted twice.
		default:
			// Recorded before the close, which is what wakes the loop that reads it. Setting it after
			// would race the streaming loop and send an ordinary detach, making the client exit instead
			// of coming back: a window closing rather than upgrading.
			if upgrade {
				if s.upgrading == nil {
					s.upgrading = make(map[*attachToken]bool, 1)
				}
				s.upgrading[tok] = true
			}
			// Recorded before the close for the same reason as the upgrade flag: closing the channel is
			// what wakes the loop that reads this, so setting it afterwards would race that loop and send
			// a bare upgrade, which reattaches to the session the client is leaving.
			if switchTo != "" {
				if s.switching == nil {
					s.switching = make(map[*attachToken]string, 1)
				}
				s.switching[tok] = switchTo
			}
			close(ch)
			asked++
		}
	}
	return asked, skipped
}

// isUpgrading reports whether this attachment's eviction was an upgrade request.
//
// Read by the streaming loop once its eviction channel closes, to decide which kind of Detached to
// send: one the client exits on, or one it comes back from.
func (s *Session) isUpgrading(tok *attachToken) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upgrading[tok]
}

// switchTarget returns the session reference this attachment was asked to switch to, or empty.
func (s *Session) switchTarget(tok *attachToken) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.switching[tok]
}

// detach releases a subscriber, reporting whether it was the last one.
func (s *Session) detach(a attachment) (last bool) {
	if a.released != nil && !a.released.CompareAndSwap(false, true) {
		return false
	}
	a.reader.Close()
	if a.token != nil {
		// Dropped here rather than in EvictClients, so the channel outlives the eviction it carries: the
		// attach loop has to still be able to select on it after the close, and removing it there would
		// leave a client blocked on a channel nothing holds.
		s.mu.Lock()
		delete(s.evicts, a.token)
		delete(s.attachments, a.token)
		delete(s.queries, a.token)
		// Dropped with the channel it describes. Left behind, an entry would accumulate for the life of
		// the session, and since tokens are pointers a later one could reuse the address and be treated
		// as an upgrade it never asked for.
		delete(s.upgrading, a.token)
		delete(s.switching, a.token)
		// Any question still outstanding with this client will never be answered now, so it is released
		// rather than left to expire. Waiting for the timeout would hold every reply queued behind it for
		// up to requestTimeout after the client that could have answered has gone.
		for _, r := range s.requests {
			if r.proxied && r.tok == a.token {
				r.proxied = false
				r.data = nil
			}
		}
		ready := s.takeReadyLocked()
		forwards := s.takeClientForwardsLocked(a.token)
		s.mu.Unlock()
		s.writeReplies(ready)

		if rows, cols, x, y, resize := s.releaseClientSize(a.token); resize {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := s.Resize(ctx, uint32(rows), uint32(cols), uint32(x), uint32(y)); err != nil {
				s.log.Warn("resizing after a client detached failed", "error", err)
			}
		}
		// Its agent goes with it, since the socket sshd made for its connection is about to, and so do its
		// forwards, whose files sshd leaves behind.
		s.syncLinks()
		removeForwards(s.log, forwards)
	}
	return s.clients.Add(-1) == 0
}

// terminalModes reports which optional terminal modes a program in the session has enabled.
//
// Used to recognize an event generated for a program that has since exited. A session with no model,
// which is any session whose terminal failed to start, reports both modes on, so nothing is ever dropped
// on the strength of state cm does not have.
func (s *Session) terminalModes() input.TerminalModes {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		return input.TerminalModes{KittyKeyboard: true, FocusReports: true}
	}
	return input.TerminalModes{
		KittyKeyboard: term.KittyKeyboardProtocol(),
		FocusReports:  term.FocusReporting(),
	}
}

// ReportFocus tells the program in the session whether anyone is watching.
//
// Only sent when the program asked for focus events (DECSET 1004). Some programs use focus to
// decide whether to render at all, or whether to raise a desktop notification instead, and a
// detached session is exactly "nobody is watching". Without this a program keeps behaving as
// though it is on screen.
//
// Written as input rather than output because that is what a terminal does: focus reports travel
// the same direction as keystrokes.
func (s *Session) ReportFocus(ctx context.Context, focused bool) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil || !term.FocusReporting() {
		return
	}

	seq := "\x1b[O" // focus out
	if focused {
		seq = "\x1b[I"
	}
	_ = s.Write(ctx, []byte(seq))
}

// Write sends input to the session's shell.
func (s *Session) Write(ctx context.Context, data []byte) error {
	return s.write(ctx, data, false, 0)
}

// WriteReply writes an answer to a query the program asked, rather than typing.
//
// Separate from Write so the shim can tell them apart, which is what lets it drop an answer whose asker
// has exited: see Session.WriteReply in internal/shim. Nothing else about the write differs.
func (s *Session) WriteReply(ctx context.Context, data []byte, querySeq seq.Shim) error {
	return s.write(ctx, data, true, querySeq)
}

func (s *Session) write(ctx context.Context, data []byte, reply bool, querySeq seq.Shim) error {
	// The write that cannot otherwise be made to fail: os.File.Write loops until the pty accepts
	// everything, so a short or failed write has no natural cause to provoke.
	if err := fault.Err(fault.BeforeShimWrite); err != nil {
		return err
	}
	resp, err := s.shim.Write(ctx, &shimv1.WriteRequest{Data: data, Reply: reply, QuerySeq: uint64(querySeq)})
	if err != nil {
		return err
	}

	// The count is checked rather than discarded, which it used to be.
	//
	// The shim reports a short write and declines to retry, deferring the decision to its caller: "the caller
	// holds the RPC and can decide, and a blocking retry here would stall the whole shim on a wedged shell."
	// That caller is here, and it was not deciding anything. A partial write looked like a complete one, so
	// the bytes that did not make it were gone and nothing said so: a client's typing silently dropped, or a
	// program left waiting for a reply cm believed it had delivered.
	//
	// Reported rather than retried, and that is a deliberate stopping point rather than laziness. Retrying
	// needs a policy, and there is nothing to calibrate one against because this does not happen: a pty write
	// goes through os.File.Write, which loops over write(2) until the buffer is consumed, so a short count
	// with no error does not arise from one. What was wrong was the silence, and an error is what turns an
	// impossible case into a loud one if it ever stops being impossible. Whoever sees it in a log can then
	// decide what a retry should look like, with a real case to look at.
	//
	// Zero is trusted, which is the compatibility case rather than an oversight. Written is a wire field, so a
	// shim built before it existed reports nothing, and that is indistinguishable from having written nothing.
	// A shim is re-exec'd from the binary on disk, so a new server paired with older shims is the ordinary
	// state after installing a build; failing every write to one would break those sessions outright.
	if n := resp.GetWritten(); n > 0 && n < uint64(len(data)) {
		return fmt.Errorf("short write to session %s: the pty took %d of %d bytes", s.id, n, len(data))
	}
	return nil
}

// Signal delivers a signal to the session's shell, and to its process group unless processOnly.
//
// The group by default, because that is what a keypress does: a pty delivers to the foreground process
// group, so signalling only the shell would leave the job the caller meant to stop still running.
func (s *Session) Signal(ctx context.Context, sig int32, processOnly bool) error {
	_, err := s.shim.Signal(ctx, &shimv1.SignalRequest{
		Signal:       sig,
		ProcessGroup: !processOnly,
	})
	return err
}

// Resize sets the session's window size, on the pty and on the terminal model.
//
// The model must track the pty or a restore would describe a screen of the wrong shape.
func (s *Session) Resize(ctx context.Context, rows, cols, xpixel, ypixel uint32) error {
	return s.resize(ctx, rows, cols, xpixel, ypixel, false)
}

// ResizeSignal is Resize, but guarantees the shell sees a window-size change even when the size is
// unchanged.
//
// Used on a fresh attach, where a program that repaints only on SIGWINCH would otherwise keep
// drawing against the snapshot just replayed. Not used for ordinary resizes, where the size really
// did change and the kernel signals on its own.
func (s *Session) ResizeSignal(ctx context.Context, rows, cols, xpixel, ypixel uint32) error {
	return s.resize(ctx, rows, cols, xpixel, ypixel, true)
}

func (s *Session) resize(ctx context.Context, rows, cols, xpixel, ypixel uint32, force bool) error {
	if _, err := s.shim.Resize(ctx, &shimv1.ResizeRequest{
		Rows: rows, Cols: cols, XPixel: xpixel, YPixel: ypixel,
		ForceSignal: force,
	}); err != nil {
		return err
	}

	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term != nil && rows > 0 && cols > 0 {
		// The pixel size the client sent is for the whole window, and libghostty wants one cell, so it is
		// divided here. This is the line the values used to die on: they arrived on the wire, were passed
		// to the shim for the pty ioctl, and then the model was resized without them, so every kitty
		// graphics placement reported itself off-screen and an image could be re-transmitted but never
		// re-placed.
		//
		// Zero when the client reported no pixel size, which stays the previous behavior rather than
		// dividing by nothing.
		cellWidth, cellHeight := cellSize(rows, cols, xpixel, ypixel)
		s.mu.Lock()
		s.gfxCellHeight = cellHeight
		s.modelRows, s.modelCols = uint16(rows), uint16(cols)
		s.mu.Unlock()
		if err := term.Resize(uint16(rows), uint16(cols), cellWidth, cellHeight); err != nil {
			return fmt.Errorf("resizing terminal model: %w", err)
		}
		s.reportSize(uint16(rows), uint16(cols))
	}
	return nil
}

// NoteCellSize records the pixel size of one cell, without reflowing anything.
//
// Needed because a client's cell metrics and the session's *size* are separate facts, and only the second
// one produces a resize. sizeForAttach returns early whenever the session is not reflowing, which is the
// normal case for a resuming client and for any client that does not own sizing, so a session could serve
// clients for its whole life without the model ever being told a cell size.
//
// What that costs is images, and only some of them, which is what made it hard to see. A placement whose
// top has scrolled above the viewport is restored by cropping the source in *pixels*, so it needs a cell
// height and is dropped without one. An unscrolled placement needs no conversion and is emitted anyway. So
// a small image displayed correctly on every client while a large one, which scrolls because it nearly
// fills the window, silently vanished. Reported as images missing on a second client after a server
// restart, where the surviving client resumes and a resume deliberately does not resize.
//
// Same rows and cols as the model already holds, so this changes no layout and reflows no text: the only
// new information is the pixel scale libghostty needs to answer where a placement is.
func (s *Session) NoteCellSize(rows, cols, xpixel, ypixel uint32) {
	if rows == 0 || cols == 0 || xpixel == 0 || ypixel == 0 {
		return
	}
	cellWidth, cellHeight := cellSize(rows, cols, xpixel, ypixel)
	if cellHeight == 0 {
		return
	}

	s.mu.Lock()
	term := s.term
	unchanged := s.gfxCellHeight == cellHeight
	s.gfxCellHeight = cellHeight
	// The model's own layout, not the caller's. A client reporting a size the session is not at must not
	// reflow it here: that is the resize path's decision, and making it a side effect of noting a cell
	// size would reintroduce the reflow-on-upgrade bug.
	modelRows, modelCols := s.modelRows, s.modelCols
	s.mu.Unlock()
	if term == nil || unchanged || modelRows == 0 || modelCols == 0 {
		return
	}

	// Under termMu for the same reason every other model call is: the pump writes to it concurrently.
	s.termMu.Lock()
	err := term.Resize(modelRows, modelCols, cellWidth, cellHeight)
	s.termMu.Unlock()
	if err != nil {
		// Costs the images on a restore and nothing else, so it is logged rather than failed: the client
		// still gets a correct screen.
		s.log.Warn("telling the model its cell size failed, restored images may be missing",
			"session", s.label, "error", err)
	}
}

// reportSize tells a program that asked for in-band size reports that the size changed.
//
// The pty ioctl above is not enough on its own. A program that enables mode 2048 stops acting on
// SIGWINCH and waits to be told in band, so without this it keeps drawing at the old size no matter how
// many times the kernel signals it. Measured: nvim held 30x100 through four consecutive resizes while
// the pty correctly reported 14x99, 9x89, 15x109, and 11x79 in turn, and a single hand-fed report moved
// it immediately.
//
// After the ioctl rather than before, so the program cannot read a size the pty does not have yet: a
// report is an invitation to call TIOCGWINSZ, and nvim does exactly that. Ordering it the other way
// makes the report a lie for as long as the two calls are apart.
//
// Sent through the same queue as every other reply, so it cannot overtake an outstanding question. A
// report arriving out of turn is consumed as the answer to whatever was asked before it, which is the
// recorded `wallfacer -h` corruption, and this is a reply the program did not ask for at a moment it may
// well be mid-query.
//
// Failures are logged rather than returned. The resize itself has already succeeded at the only layer
// that must not fail, and refusing a resize because a capability query failed would trade a stale
// repaint for a broken session.
func (s *Session) reportSize(rows, cols uint16) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		return
	}
	report, err := term.SizeReport(rows, cols)
	if err != nil {
		s.log.Warn("reading the in-band resize mode failed, so no size report was sent",
			"session", s.label, "error", err)
		return
	}
	if len(report) == 0 {
		return
	}
	s.queueOrWriteReply([][]byte{report})
}

// Read renders the tail of the session's contents, with soft-wrapped lines optionally rejoined.
//
// Separate from History because the audiences differ: History exists so a person can page or pipe the
// whole scrollback, while this exists so a program can parse a bounded amount of it.
func (s *Session) Read(lines int, unwrap bool) ([]byte, error) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		// No emulator, so nothing can be rendered. Nil rather than an error, matching History: the
		// session works, this particular view does not.
		return nil, nil
	}
	return term.Tail(lines, unwrap)
}

// ReadVT returns the last lines of the session's output as escape sequences.
//
// The raw counterpart of Read, so `cm read --raw` can bound its output the way the plain form does. `cm history
// --format vt` renders the whole scrollback and has no line limit, which is the gap this fills.
func (s *Session) ReadVT(lines int) ([]byte, error) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		return nil, nil
	}
	return term.TailVT(lines)
}

// History renders the session's contents, scrollback included.
//
// Returns nothing rather than an error when there is no terminal model: a session without one
// works, it simply has no history to render, and failing would be a worse answer than empty.
func (s *Session) History(format HistoryFormat) ([]byte, error) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		return nil, nil
	}
	switch format {
	case HistoryVT:
		return term.VT()
	case HistoryHTML:
		return term.HTML()
	case HistoryANSI:
		return term.ANSI()
	default:
		return term.Plain()
	}
}

// OpenHistory starts a page-at-a-time walk of the session's contents. A session without a terminal model has
// no history, which is reported as a nil reader rather than an error, for the reason History gives.
func (s *Session) OpenHistory() (vt.HistoryReader, error) {
	s.mu.Lock()
	term := s.term
	s.mu.Unlock()
	if term == nil {
		return nil, nil
	}
	return term.OpenHistory()
}

// HistoryFormat selects how History renders contents.
type HistoryFormat int

const (
	// HistoryPlain is plain text, for piping.
	HistoryPlain HistoryFormat = iota
	// HistoryVT preserves colors and styling as escape sequences.
	HistoryVT
	// HistoryHTML preserves styling as HTML.
	HistoryHTML
	// HistoryANSI is text with its colors and styling, for a pager.
	HistoryANSI
)

// Shutdown terminates the session's shell and its shim.
func (s *Session) Shutdown(ctx context.Context, force bool, sig int32) (surviving []int32, err error) {
	if sig > 0 {
		s.warnIfSignalMaySubstitute(ctx, force, sig)
	}
	resp, err := s.shim.Shutdown(ctx, &shimv1.ShutdownRequest{Force: force, Signal: sig})
	if err != nil {
		return nil, err
	}
	// Empty from an older shim as well as from a clean shutdown, which the proto notes. That ambiguity
	// only ever costs a warning, so it is not worth a capability probe.
	if len(resp.SurvivingPids) > 0 {
		s.log.Warn("processes survived the shutdown signal",
			"pgid", resp.SignalledPgid, "surviving", resp.SurvivingPids)
	}
	return resp.SurvivingPids, nil
}

// warnIfSignalMaySubstitute records that a shim may not send the signal it was asked for.
//
// ShutdownRequest.signal is additive, so a shim predating it ignores the field and derives the signal
// from force alone: SIGHUP, or SIGKILL when forced. shim.proto has always said the server "logs it rather
// than pretending the signal was delivered", and no such log existed. `cm kill --signal TERM` against
// such a shim sent SIGHUP and reported success, which matters because the reason to name a signal is that
// the job traps it: something deliberately catching SIGTERM to finish writing a file got hung up on
// instead, and nothing anywhere recorded the substitution.
//
// Three outcomes, and all three are reachable, which is why capability.Support is not a bool:
//
//   - Present: the shim honors it. Silent, and this is the only case where nothing needs saying.
//   - Absent: the shim reports capabilities and not this one. Conclusive, so the log says what happened.
//   - Unknown: the shim predates capability reporting, which today is every running shim. The log has to
//     hedge, and it stops hedging on its own as sessions turn over onto builds that report.
//
// Before the RPC rather than after, matching Manager.Kill: this is the record that survives a shim dying
// mid-shutdown, and after the shell is signalled there may be nothing left to ask.
func (s *Session) warnIfSignalMaySubstitute(ctx context.Context, force bool, sig int32) {
	instead := syscall.SIGHUP
	if force {
		instead = syscall.SIGKILL
	}

	switch s.ShimCapabilities(ctx).Supports(capability.ShutdownSignal) {
	case capability.Present:
	case capability.Absent:
		s.log.Warn("the session's shim does not honor an explicit shutdown signal, so it sent a different one",
			"session", s.id, "asked", syscall.Signal(sig), "sent", instead)
	case capability.Unknown:
		s.log.Warn("cannot confirm the session's shim honors an explicit shutdown signal, since it predates "+
			"capability reporting; if it also predates the signal field it sent a different one",
			"session", s.id, "asked", syscall.Signal(sig), "would_send", instead)
	}
}

// State queries the shim directly, which is the authority on whether a session is alive.
func (s *Session) State(ctx context.Context) (*shimv1.StateResponse, error) {
	st, err := s.shim.State(ctx, &shimv1.StateRequest{})
	if err != nil {
		return nil, err
	}
	// Recorded on the way past, so a caller asking about capabilities later usually needs no round trip
	// of its own. Every reply carries them and they cannot change.
	s.capsMu.Lock()
	s.shimCaps, s.capsAsked = capability.Parse(st.GetCapabilities()), true
	s.shimBuild = st.GetVersion()
	s.capsMu.Unlock()
	return st, nil
}

// ShimCapabilities reports what this session's shim can do, asking it once if nothing has yet.
//
// The zero Set when the shim cannot be reached, which answers capability.Unknown to everything. That is
// the right degradation: an unreachable shim has told us nothing, and concluding a capability is absent
// from a failed call would make a network problem look like an old build.
func (s *Session) ShimCapabilities(ctx context.Context) capability.Set {
	s.capsMu.Lock()
	asked, caps := s.capsAsked, s.shimCaps
	s.capsMu.Unlock()
	if asked {
		return caps
	}
	st, err := s.State(ctx)
	if err != nil {
		return capability.Set{}
	}
	return capability.Parse(st.GetCapabilities())
}

// shimBuildCached reports the shim's build if it is already known, without a round trip.
//
// What List uses. Asking here instead would cost one round trip per session on a command the TUI runs
// interactively, which is the cost `cm doctor` accepts and `cm list` must not: 40 sessions is 40 dials.
// Empty is normal early in a session's life and shows as unknown.
func (s *Session) shimBuildCached() string {
	s.capsMu.Lock()
	defer s.capsMu.Unlock()
	return s.shimBuild
}

// ShimBuild reports the build this session's shim is running, asking it once if nothing has.
//
// Empty when the shim cannot be reached or is too old to report one, and the caller shows that as unknown
// rather than guessing: a shim predating version reporting is itself a build difference, and naming it as
// the server's build would be a lie in exactly the case this exists to expose.
func (s *Session) ShimBuild(ctx context.Context) string {
	s.capsMu.Lock()
	asked, build := s.capsAsked, s.shimBuild
	s.capsMu.Unlock()
	if asked {
		return build
	}
	st, err := s.State(ctx)
	if err != nil {
		return ""
	}
	return st.GetVersion()
}

// setLabel records a name to call this session by in messages and logs.
//
// Last one wins, which is right for a session with several names: whichever the caller most recently
// reached it by is the one they are thinking in.
func (s *Session) setLabel(name string) {
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.label = name
}

// ID returns the session's identity.
func (s *Session) ID() string { return s.id }

// Label returns what to call this session when talking to a person.
func (s *Session) Label() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.label
}
