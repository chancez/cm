package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/chancez/cm/internal/remote"
)

// sharedHold keeps a remote's shared ssh connection open for an attachment, with the host's local_forwards
// on it, so a port forwarded from the host stays reachable here while any window to it is open.
//
// Separate from the attachment's own connection on purpose. That one is keyed or dedicated whenever the
// agent or a [[remote.forward]] socket is forwarded (see remote.Dialing), so it may never touch the shared
// master, and the master would expire ControlPersist after the last short cm command while windows are
// still open. One hold per attachment rather than one per host because nothing here outlives its process
// without becoming a daemon: each window keeps the master, and the master goes when the last window does.
//
// Safe for concurrent use: ensure runs from the attach loop, and the hold it starts ends on its own.
type sharedHold struct {
	target   remote.Target
	dialing  remote.Dialing
	forwards []remote.LocalForward
	log      *slog.Logger
	// record is where forwards that were set up are written down. See forwardRecord.
	record forwardRecord

	// run runs a short ssh command and returns what it printed. Nil runs it for real; a test supplies one.
	run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// start starts the holder and returns a channel closed when it exits. Nil starts it for real.
	start func(name string, args []string, log *slog.Logger) (<-chan struct{}, error)

	mu sync.Mutex
	// active is true from ensure starting the sequence until the holder it started exits, or the sequence
	// fails before starting one.
	active bool
}

// holdStepTimeout bounds each short ssh command of the sequence. Opening the master is a full connection,
// 0.26 to 0.32s to a host on the same LAN, and ssh's own ConnectTimeout is 10s; past this something is wrong
// and the next reconnect tries again.
const holdStepTimeout = 30 * time.Second

// ensure starts the sequence that opens the master, asks it for the forwards, and holds it, unless one is
// already running. Returns at once: nothing an attachment shows depends on it.
//
// Called after every dial rather than once, because a master ends with the link: a sleeping laptop takes
// the master, its forwards, and the holder with it, and the attachment's reconnect is the moment the link
// is known to be back.
func (h *sharedHold) ensure() {
	h.mu.Lock()
	if h.active {
		h.mu.Unlock()
		return
	}
	h.active = true
	h.mu.Unlock()

	go h.establish()
}

// establish is the sequence. Not bound to the dial's context: the attach loop cancels that when a dial
// returns, and an ssh tied to it is killed the moment it connects.
func (h *sharedHold) establish() {
	done := func() {
		h.mu.Lock()
		h.active = false
		h.mu.Unlock()
	}

	name, args, ok := h.target.OpenCommand(h.dialing)
	if !ok {
		done()
		return
	}
	if out, err := h.runStep(name, args); err != nil {
		h.log.Warn("opening the shared connection for local forwards", "err", err, "ssh", sshSaid(out))
		done()
		return
	}
	var added []remote.LocalForward
	for _, f := range h.forwards {
		name, args, _ := h.target.ForwardCommand(h.dialing, f)
		// One failure is that port alone, most often one already in use here, and the others still go.
		if out, err := h.runStep(name, args); err != nil {
			h.log.Warn("local forward not set up", "forward", f.String(), "err", err, "ssh", sshSaid(out))
			continue
		}
		added = append(added, f)
	}
	// So `cm forward --cancel` by port finds these too.
	if err := h.record.add(added); err != nil {
		h.log.Warn("recording local forwards", "err", err)
	}

	name, args, _ = h.target.HoldCommand(h.dialing)
	start := h.start
	if start == nil {
		start = startHolder
	}
	exited, err := start(name, args, h.log)
	if err != nil {
		h.log.Warn("holding the shared connection", "err", err)
		done()
		return
	}
	<-exited
	done()
}

func (h *sharedHold) runStep(name string, args []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), holdStepTimeout)
	defer cancel()
	run := h.run
	if run == nil {
		run = runSSH
	}
	return run(ctx, name, args...)
}

// runSSH runs a short ssh command and returns everything it printed.
func runSSH(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// The master an opener starts is its child and is handed the same output, so without a bound Wait could
	// wait on it for as long as it lives.
	cmd.WaitDelay = time.Second
	// A session of its own, because the master an opener starts outlives it in the opener's session, which
	// is the terminal window's. Closing that window hung the master up, and with it the forwards and every
	// other window's hold: measured with two windows attached, the second window's holder exited 255 the
	// moment the first window closed.
	cmd.SysProcAttr = newDetachedSysProcAttr()
	return cmd.CombinedOutput()
}

// startHolder starts a holder whose stdin is a pipe only this process has, so it ends when this process
// does, however that happens, rather than needing anyone to stop it.
//
// Stdout goes nowhere, since `cat` of a stdin nobody writes prints nothing. Stderr goes to the client log
// rather than to the terminal the attachment owns: see the one-writer rule in docs/architecture.md.
func startHolder(name string, args []string, log *slog.Logger) (<-chan struct{}, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(name, args...)
	cmd.Stdin = r
	cmd.Stderr = logWriter{log}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return nil, err
	}
	r.Close()

	exited := make(chan struct{})
	go func() {
		defer close(exited)
		err := cmd.Wait()
		// Closed only here, which is also what keeps it from being collected while the holder runs: an
		// unreachable *os.File is closed by its finalizer, and that would end the hold at the next GC.
		w.Close()
		log.Info("shared connection hold ended", "err", err)
	}()
	return exited, nil
}

// logWriter writes each line it is given to a log.
type logWriter struct{ log *slog.Logger }

func (l logWriter) Write(p []byte) (int, error) {
	for line := range strings.Lines(string(p)) {
		if line = strings.TrimSpace(line); line != "" {
			l.log.Warn("ssh", "said", line)
		}
	}
	return len(p), nil
}

// holdShared makes the dialer keep the shared connection and this host's local_forwards for as long as the
// attachment runs. Nothing when the remote shares no connection, since there is then no master for a
// forward to live on.
//
// For every attachment, read-only ones included and whether or not the host has local_forwards: a person is
// at this machine either way, and `cm forward` can add a port to a host that configures none, which lasts
// only as long as something holds the master.
func (g *globals) holdShared(d *remoteDialer, log *slog.Logger) error {
	named, _, err := g.namedRemote()
	if err != nil {
		return err
	}
	dialing := d.shared()
	if d.target.SharedPath(dialing) == "" {
		return nil
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	d.hold = &sharedHold{
		target:   d.target,
		dialing:  dialing,
		forwards: named.LocalForwards,
		log:      log,
		record:   recordFor(d.target, dialing),
	}
	return nil
}

// shared is how this dialer reaches the shared connection, without anything particular to one attachment.
func (d *remoteDialer) shared() remote.Dialing {
	return remote.Dialing{Command: d.command, ControlDir: d.controlDir, ControlPersist: d.persist}
}

// sshSaid is ssh's output as text. ssh ends a line with \r\n when stderr is not a terminal, so as a value in a
// log line or an error message every line but the last would end in a stray \r.
func sshSaid(out []byte) string {
	return strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n"))
}
