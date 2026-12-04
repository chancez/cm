package server

import (
	"context"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// A client is dropped once it has been silent for heartbeatMisses intervals, and not while it is heard.
func TestWatchHeartbeat(t *testing.T) {
	const every = 15 * time.Second
	tests := []struct {
		name string
		// talks is whether the client keeps sending.
		talks bool
		// wait is how long the test lets pass.
		wait time.Duration
		want bool
	}{
		{name: "silent for less than the allowance", wait: heartbeatMisses * every, want: false},
		{name: "silent past the allowance", wait: (heartbeatMisses + 1) * every, want: true},
		{name: "heard throughout", talks: true, wait: 10 * heartbeatMisses * every, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var last atomic.Int64
				last.Store(time.Now().UnixNano())
				lastHeard := func() time.Time { return time.Unix(0, last.Load()) }
				stop := make(chan struct{})
				var dropped atomic.Bool
				done := make(chan struct{})
				go func() {
					defer close(done)
					watchHeartbeat(lastHeard, every, stop, func() { dropped.Store(true) })
				}()

				for end := time.Now().Add(tt.wait); time.Now().Before(end); {
					time.Sleep(every / 2)
					if tt.talks {
						last.Store(time.Now().UnixNano())
					}
				}
				synctest.Wait()
				if got := dropped.Load(); got != tt.want {
					t.Errorf("dropped after %v = %v, want %v", tt.wait, got, tt.want)
				}
				close(stop)
				<-done
			})
		})
	}
}

// A client that vanishes without coming back is dropped, taking its forwarded socket and its place in the
// client count with it.
//
// The case client_instance cannot cover, since that needs the client to return. The stream here is dead
// and blocked sending, as one held by an sshd that never noticed is, so the attachment's own loop cannot
// be what notices.
func TestASilentClientIsDropped(t *testing.T) {
	mgr, st, _ := newTestManager(t, nil)
	ctx := context.Background()

	rec := startShimFor(t, shimConfigFor("silent", "while :; do echo tick; sleep 0.05; done"))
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
	sock := fakeAgent(t, dir, "fwd.sock")

	streamCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	dead := &deadStream{fakeAttachStream: newHeldFakeStream(streamCtx, openReq(&serverv1.Open{
		Session: "silent", Rows: 24, Cols: 80, ClientPid: 99, HeartbeatMs: 20,
		Forwards: map[string]string{fnoxVar: sock},
	}))}
	go func() { _ = svc.Attach(streamCtx, dead) }()
	sess := waitForClients(t, mgr, "silent", 1)

	pollUntil(t, "the silent client to be dropped", func() bool { return sess.Clients() == 0 })
	_, statErr := os.Stat(sock)
	got := struct {
		Attached      []AttachedClientInfo
		SocketRemoved bool
	}{sess.AttachedClients(), os.IsNotExist(statErr)}
	want := struct {
		Attached      []AttachedClientInfo
		SocketRemoved bool
	}{[]AttachedClientInfo{}, true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("after the drop = %+v, want %+v", got, want)
	}
}
