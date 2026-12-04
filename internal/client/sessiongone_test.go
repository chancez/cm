package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/chancez/cm/internal/store"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// A reconnect the server refuses because it has no record of the session ends the attachment, unless the
// server's database is not the one that issued the session, which starts it again by name.
//
// It retried forever. A remote VM was destroyed and recreated under the same ssh alias, and every window
// attached to it asked the new server for an ID only the old one had issued, every 250ms, for as long as
// the window stayed open. The server answering at all is what separates this from an outage.
func TestReconnectToAServerWithNoRecordOfTheSession(t *testing.T) {
	// The error as text, since one from the server crossed the socket and is not a value built here.
	type attached struct {
		res Result
		err string
	}
	gone := (&SessionGoneError{Session: "work", ID: "mnd59ns4"}).Error()
	tests := []struct {
		name string
		// asked is the reference the client was started with.
		asked string
		// issuedBy is the instance the first Opened reports, and now the one Status reports.
		issuedBy, now string
		readOnly      bool
		// refuse is what the server answers an Open starting the session again with, nil to create it.
		refuse error
		want   attached
		// reopened is the reference the third connection asks for, empty when there is none.
		reopened string
	}{
		{
			name:  "removed from the same server",
			asked: "work", issuedBy: "aaaa0001", now: "aaaa0001",
			want: attached{
				res: Result{Session: "work", SessionID: "mnd59ns4", storeInstance: "aaaa0001"},
				err: gone,
			},
		},
		{
			name:  "server predating instances",
			asked: "work",
			want: attached{
				res: Result{Session: "work", SessionID: "mnd59ns4"},
				err: gone,
			},
		},
		{
			name:  "database replaced",
			asked: "work", issuedBy: "aaaa0001", now: "bbbb0002",
			want: attached{
				res: Result{Session: "work", SessionID: "dhemynxc", storeInstance: "bbbb0002", Exited: true},
			},
			reopened: "work",
		},
		{
			// Waited out as an outage before, forever, since the window had had a session: a recreated
			// host without the directory a command asked for refuses it on every attempt.
			name:  "database replaced, starting again refused",
			asked: "work", issuedBy: "aaaa0001", now: "bbbb0002",
			refuse: errors.New("directory /home/u/gone does not exist, so the command was not run"),
			want: attached{
				res: Result{Session: "work", SessionID: "mnd59ns4", storeInstance: "aaaa0001"},
				err: "rpc error: code = Unknown desc = directory /home/u/gone does not exist, so the command was not run",
			},
			reopened: "work",
		},
		{
			name:  "database replaced under a window attached by ID",
			asked: "@mnd59ns4", issuedBy: "aaaa0001", now: "bbbb0002",
			want: attached{
				res: Result{Session: "work", SessionID: "mnd59ns4", storeInstance: "aaaa0001"},
				err: gone,
			},
		},
		{
			name:  "database replaced under a follower",
			asked: "work", issuedBy: "aaaa0001", now: "bbbb0002", readOnly: true,
			want: attached{
				res: Result{Session: "work", SessionID: "mnd59ns4", storeInstance: "aaaa0001"},
				err: gone,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "cmc")
			if err != nil {
				t.Fatalf("MkdirTemp() error = %v", err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			socket := filepath.Join(dir, "s.sock")

			// The first connection opens the session and drops, as a server going away does. The second is
			// a server with no record of it. A third, by name, creates the session and it exits.
			svc := stubService{status: &serverv1.StatusResponse{StoreInstance: tt.now}}
			svc.handle = func(n int, srv serverv1.Server_AttachServer) error {
				switch n {
				case 1:
					return srv.Send(&serverv1.AttachResponse{
						Event: &serverv1.AttachResponse_Opened{Opened: &serverv1.Opened{
							Session: "work", SessionId: "mnd59ns4", StoreInstance: tt.issuedBy,
						}},
					})
				case 2:
					return fmt.Errorf("%q: %w", "mnd59ns4", store.ErrNotFound)
				}
				if tt.refuse != nil {
					return tt.refuse
				}
				if err := srv.Send(&serverv1.AttachResponse{
					Event: &serverv1.AttachResponse_Opened{Opened: &serverv1.Opened{
						Session: "work", SessionId: "dhemynxc", Created: true, StoreInstance: tt.now,
					}},
				}); err != nil {
					return err
				}
				return srv.Send(&serverv1.AttachResponse{
					Event: &serverv1.AttachResponse_Exited{Exited: &serverv1.Exited{}},
				})
			}
			serveStubOn(t, socket, &svc)
			tty, opts := attachOpts(t, socket)
			opts.Session = tt.asked
			opts.ReadOnly = tt.readOnly

			done := make(chan attached, 1)
			go func() {
				res, err := Attach(context.Background(), tty, opts)
				var text string
				if err != nil {
					text = err.Error()
				}
				done <- attached{res, text}
			}()

			select {
			case got := <-done:
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("Attach() = %+v, want %+v", got, tt.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("Attach() still retrying after %d connections, want it to end once the server has "+
					"no record of the session: the record outlives the shell, so nothing brings it back",
					svc.connections())
			}

			var reopened string
			opens := svc.openMessages()
			if len(opens) > 2 {
				reopened = opens[2].Session
				// Asked as a return rather than as the command's first run, and as a fresh attach: the
				// position belongs to the session that was lost. And saying why, for the new session's first
				// line.
				type reopening struct {
					ifRunning  serverv1.IfRunning
					resumeFrom *uint64
					notice     string
				}
				got := reopening{opens[2].IfRunning, opens[2].ResumeFromSeq, opens[2].Notice}
				want := reopening{
					ifRunning: serverv1.IfRunning_IF_RUNNING_ATTACH,
					notice:    "cm: this host's cm state was replaced; work (@mnd59ns4) is gone and this is a new session",
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("reopening Open = %+v, want %+v", got, want)
				}
			}
			wantOpens := 2
			if tt.reopened != "" {
				wantOpens = 3
			}
			if got, want := [2]any{len(opens), reopened}, [2]any{wantOpens, tt.reopened}; got != want {
				t.Errorf("(opens, reopened as) = %v, want %v", got, want)
			}
		})
	}
}
