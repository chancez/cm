package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/chancez/cm/internal/store"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// A reconnect the server refuses because it has no record of the session ends the attachment.
//
// It retried forever. A remote VM was destroyed and recreated under the same ssh alias, and every window
// attached to it asked the new server for an ID only the old one had issued, every 250ms, for as long as
// the window stayed open. The server answering at all is what separates this from an outage.
func TestAttachEndsWhenTheServerHasNoRecordOfTheSession(t *testing.T) {
	dir, err := os.MkdirTemp("", "cmc")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")

	// The first connection opens the session and drops, as a server going away does. Every later one is a
	// server that never had it.
	var svc stubService
	svc.handle = func(n int, srv serverv1.Server_AttachServer) error {
		if n == 1 {
			return srv.Send(&serverv1.AttachResponse{
				Event: &serverv1.AttachResponse_Opened{Opened: &serverv1.Opened{
					Session: "work", SessionId: "mnd59ns4",
				}},
			})
		}
		return fmt.Errorf("%q: %w", "mnd59ns4", store.ErrNotFound)
	}
	serveStubOn(t, socket, &svc)
	tty, opts := attachOpts(t, socket)

	type attached struct {
		res Result
		err error
	}
	done := make(chan attached, 1)
	go func() {
		res, err := Attach(context.Background(), tty, opts)
		done <- attached{res, err}
	}()

	select {
	case got := <-done:
		want := attached{
			res: Result{Session: "work", SessionID: "mnd59ns4"},
			err: &SessionGoneError{Session: "work", ID: "mnd59ns4"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Attach() = %+v, want %+v", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Attach() still retrying after %d connections, want it to end once the server has no "+
			"record of the session: the record outlives the shell, so nothing brings it back", svc.connections())
	}
	if got := svc.connections(); got != 2 {
		t.Errorf("connections = %d, want 2: the first refusal is the answer", got)
	}
}
