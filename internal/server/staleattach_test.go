package server

import (
	"context"
	"os"
	"reflect"
	"testing"
	"time"

	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// deadStream is an attach stream whose far end has died without the server hearing: what sshd without
// ClientAlive leaves after a laptop sleeps. The Open arrives, the first reply goes out, and from then on
// nothing is received and every send blocks, as a write does once a dead TCP connection's buffers fill.
type deadStream struct {
	*fakeAttachStream
	sends int
}

func (d *deadStream) Send(resp *serverv1.AttachResponse) error {
	d.mu.Lock()
	d.sends++
	n := d.sends
	d.mu.Unlock()
	if n > 1 {
		<-d.ctx.Done()
		return d.ctx.Err()
	}
	return d.fakeAttachStream.Send(resp)
}

func (d *deadStream) SendMsg(m any) error {
	return d.Send(m.(*serverv1.AttachResponse))
}

// A client that comes back leaves one attachment, whatever happened to the stream it had before.
//
// Observed: two remote clients resumed after a laptop slept for 1h13m, and the far server listed four
// attachments for each, all attached. None had ended because sshd never noticed the connections die, so
// each kept its place in the client count and the forwarded socket it offered: 24 files piled up in /tmp,
// since those are removed only when an attachment detaches. The stale attachment here is blocked sending,
// the worst case, so its own loop cannot be what cleans it up.
func TestAReturningClientReplacesTheAttachmentItLeftBehind(t *testing.T) {
	mgr, st, _ := newTestManager(t, nil)
	ctx := context.Background()

	rec := startShimFor(t, shimConfigFor("stale", "while :; do echo tick; sleep 0.05; done"))
	rec.State = "running"
	recordSession(t, st, rec)
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	svc := NewService(mgr)

	dir, err := os.MkdirTemp("", "cmf")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	oldSock := fakeAgent(t, dir, "old.sock")
	newSock := fakeAgent(t, dir, "new.sock")

	streamCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	open := func(sock string) *serverv1.AttachRequest {
		return openReq(&serverv1.Open{
			Session: "stale", Rows: 24, Cols: 80, ClientPid: 4242, ClientInstance: "window-1",
			Forwards: map[string]string{fnoxVar: sock},
		})
	}

	dead := &deadStream{fakeAttachStream: newHeldFakeStream(streamCtx, open(oldSock))}
	go func() { _ = svc.Attach(streamCtx, dead) }()
	sess := waitForClients(t, mgr, "stale", 1)
	// Blocked sending the session's output, past the point its own loop could notice anything.
	pollUntil(t, "the stale attachment to block sending", func() bool {
		dead.mu.Lock()
		defer dead.mu.Unlock()
		return dead.sends > 1
	})

	back := newHeldFakeStream(streamCtx, open(newSock))
	defer back.closeStream()
	go func() { _ = svc.Attach(streamCtx, back) }()

	pollUntil(t, "the returning client to be opened", func() bool { return len(back.sent()) > 0 })
	if got := sess.Clients(); got != 1 {
		t.Errorf("Clients() = %d after the client came back, want 1", got)
	}
	var pids []int32
	for _, c := range sess.AttachedClients() {
		pids = append(pids, c.PID)
	}
	if want := []int32{4242}; !reflect.DeepEqual(pids, want) {
		t.Errorf("attached client pids = %v, want %v", pids, want)
	}
	_, oldErr := os.Stat(oldSock)
	_, newErr := os.Stat(newSock)
	if got, want := [2]bool{os.IsNotExist(oldErr), os.IsNotExist(newErr)}, [2]bool{true, false}; got != want {
		t.Errorf("[old socket removed, new socket removed] = %v, want %v", got, want)
	}
}

// An attachment with no instance is never dropped by another one, which is every older client and every
// Open that is not a client's own attachment.
func TestAnAttachmentWithoutAnInstanceIsNotReplaced(t *testing.T) {
	mgr, st, _ := newTestManager(t, nil)
	ctx := context.Background()

	rec := startShimFor(t, shimConfigFor("noinst", "sleep 10"))
	rec.State = "running"
	recordSession(t, st, rec)
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	svc := NewService(mgr)

	streamCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for range 2 {
		s := newHeldFakeStream(streamCtx, openReq(&serverv1.Open{Session: "noinst", Rows: 24, Cols: 80, ClientPid: 7}))
		defer s.closeStream()
		go func() { _ = svc.Attach(streamCtx, s) }()
	}
	waitForClients(t, mgr, "noinst", 2)
}
