package client

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chancez/cm/internal/transport"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// The detach key leaves a client that is waiting for its server, both between attempts and while one is in
// flight.
//
// Observed: a window attached to a session on a remote host that had shut down could not be left at all.
// The reconnect loop read no input, so the detach key queued behind a server that was not coming back,
// and the only ways out were closing the window or finding the client's pid and killing it. The dial case
// is the one a dead remote produces: each attempt is an ssh waiting out its connect timeout, so the client
// spends nearly all of the outage inside a dial rather than in the sleep between them.
func TestDetachKeyLeavesAnOutage(t *testing.T) {
	tests := []struct {
		name string
		// dial replaces the connection after the first, or nil to dial the socket, which the test stops.
		dial func(ctx context.Context) (transport.Conn, serverv1.ServerClient, error)
	}{
		{name: "between attempts"},
		{
			name: "during a dial",
			// A host that never answers: the dial lasts until it is cancelled.
			dial: func(ctx context.Context) (transport.Conn, serverv1.ServerClient, error) {
				<-ctx.Done()
				return nil, nil, ctx.Err()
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

			var svc stubService
			svc.handle = func(_ int, srv serverv1.Server_AttachServer) error {
				return sendOpened(srv, "t", 0)
			}
			stop := serveStubOn(t, socket, &svc)

			tty, keys, opts := outageAttachOpts(t, socket)
			var dials atomic.Int32
			opts.Dial = func(ctx context.Context) (transport.Conn, serverv1.ServerClient, error) {
				if dials.Add(1) > 1 && tt.dial != nil {
					return tt.dial(ctx)
				}
				conn, cl, err := transport.DialServer(socket)
				return conn, cl, err
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type attached struct {
				result Result
				err    error
			}
			done := make(chan attached, 1)
			go func() {
				result, err := Attach(ctx, tty, opts)
				done <- attached{result, err}
			}()

			// Connected once, so past the never-connected path and into the outage.
			waitFor(t, 5*time.Second, func() bool { return svc.connections() >= 1 })
			stop()
			// A dial past the first: the loop is retrying, and in the dial case is blocked inside one.
			waitFor(t, 5*time.Second, func() bool { return dials.Load() >= 2 })

			if _, err := keys.Write([]byte{0x1c}); err != nil {
				t.Fatalf("writing the detach key: %v", err)
			}

			select {
			case got := <-done:
				want := attached{result: Result{Session: "t", Detached: true}}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("Attach() = %+v, want %+v", got, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Attach() still waiting for the server after the detach key was pressed")
			}
		})
	}
}

// What is typed during an outage reaches the session once the server returns.
//
// The guard on the other half of reading input during an outage: a read taken off the terminal while no
// connection exists is a keystroke this client now owns, and dropping it would lose typing exactly when the
// server restarts, which the channel holding it used to prevent.
func TestTypingDuringAnOutageReachesTheSession(t *testing.T) {
	dir, err := os.MkdirTemp("", "cmc")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")

	typed := make(chan []byte, 16)
	var svc stubService
	svc.handle = func(n int, srv serverv1.Server_AttachServer) error {
		if err := sendOpened(srv, "t", 0); err != nil {
			return err
		}
		if n == 1 {
			// Dropped at once, so the client is in an outage when the test types.
			return nil
		}
		for {
			req, err := srv.Recv()
			if err != nil {
				return err
			}
			if in := req.GetInput(); in != nil {
				typed <- in.Data
			}
		}
	}
	stop := serveStubOn(t, socket, &svc)

	tty, keys, opts := outageAttachOpts(t, socket)
	var dials atomic.Int32
	opts.Dial = func(context.Context) (transport.Conn, serverv1.ServerClient, error) {
		dials.Add(1)
		return transport.DialServer(socket)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Attach(ctx, tty, opts)
	}()
	// Returned before the cleanup closes its terminal, whose reader would otherwise race the close.
	defer func() {
		cancel()
		<-done
	}()

	waitFor(t, 5*time.Second, func() bool { return svc.connections() >= 1 })
	stop()
	// Retrying, so what is typed now is read during the outage rather than by a connection.
	waitFor(t, 5*time.Second, func() bool { return dials.Load() >= 3 })
	if _, err := keys.Write([]byte("echo hi")); err != nil {
		t.Fatalf("typing: %v", err)
	}
	// Read before the server returns, which is the case under test.
	time.Sleep(3 * reconnectInterval)
	serveStubOn(t, socket, &svc)

	var got []byte
	deadline := time.After(5 * time.Second)
	for string(got) != "echo hi" {
		select {
		case data := <-typed:
			got = append(got, data...)
		case <-deadline:
			t.Fatalf("the session received %q, want %q", got, "echo hi")
		}
	}
}

// Everything but the detach key reaches the next attachment as the reads it was, so the attachment's own
// handling still applies to it: a prefix key typed during an outage opens the overlay rather than being
// typed into the shell.
func TestOutageInputHandsBackWhatWasTyped(t *testing.T) {
	data := make(chan []byte)
	in := newTestInput(data, make(chan error, 1))
	o := &outageInput{in: in, detach: (&Options{}).detachKeySet()}

	detached := o.during(context.Background(), func(context.Context) {
		data <- []byte("ls")
		data <- []byte("\x02c")
	})
	if detached {
		t.Fatal("during() = true, want false: nothing typed was the detach key")
	}
	o.release()

	select {
	case got := <-in.next():
		if want := []byte("ls\x02c"); !reflect.DeepEqual(got, want) {
			t.Errorf("next() delivered %q, want %q", got, want)
		}
	default:
		t.Fatal("next() delivered nothing, want what was typed during the outage")
	}
	if got := in.next(); got != (<-chan []byte)(data) {
		t.Error("next() still on the replay after draining it, want the terminal")
	}
}

// A detach key split across two reads is still the detach key.
//
// The kitty keyboard protocol sends ctrl-\ as a CSI sequence, and terminal input arrives in arbitrary
// pieces, so searching each read alone would miss a press that straddles them.
func TestOutageInputFindsASplitDetachKey(t *testing.T) {
	key, err := ParseDetachKey(DefaultDetachKey)
	if err != nil {
		t.Fatalf("ParseDetachKey() error = %v", err)
	}
	o := &outageInput{in: newTestInput(make(chan []byte), make(chan error, 1)), detach: keySet{key}}

	if o.take([]byte("\x1b[92;")) {
		t.Fatal("take() = true on half a key, want false")
	}
	if !o.take([]byte("5u")) {
		t.Error("take() = false once the key completed, want true")
	}
}

// outageAttachOpts is attachOpts with the input left open, so a test can type into the attachment.
func outageAttachOpts(t *testing.T, socket string) (*TTY, *os.File, Options) {
	t.Helper()

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe() error = %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe() error = %v", err)
	}
	// Drained, or a write from the client blocks once the pipe buffer fills.
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := outR.Read(buf); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		inW.Close()
		inR.Close()
		outR.Close()
		outW.Close()
	})

	tty, err := OpenTTY(inR, outW)
	if err != nil {
		t.Fatalf("OpenTTY() error = %v", err)
	}
	return tty, inW, Options{Session: "test", SocketPath: socket}
}

// A connection made after an outage stays up once the dial has returned.
//
// Observed: two remote clients that had waited out a laptop's sleep re-attached every two seconds for as
// long as they ran, and the server kept the attachment each one left behind, forwarded sockets and all.
// The dial that ends an outage runs under outageInput.during, which cancels its context on the way out,
// and a remote connection is an ssh process whose life that context bounds, so every connection was killed
// the moment it was made. The Dial here ties the connection to its context the way transport.DialCommand
// does.
func TestAConnectionMadeDuringAnOutageOutlivesTheDial(t *testing.T) {
	dir, err := os.MkdirTemp("", "cmc")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")

	var svc stubService
	svc.handle = func(n int, srv serverv1.Server_AttachServer) error {
		if err := sendOpened(srv, "t", 0); err != nil {
			return err
		}
		if n == 1 {
			// Dropped at once, so the next dial is made during an outage.
			return nil
		}
		for {
			req, err := srv.Recv()
			if err != nil {
				return err
			}
			if req.GetDetach() != nil {
				return nil
			}
		}
	}
	serveStubOn(t, socket, &svc)

	tty, keys, opts := outageAttachOpts(t, socket)
	var dials atomic.Int32
	opts.Dial = func(ctx context.Context) (transport.Conn, serverv1.ServerClient, error) {
		dials.Add(1)
		conn, cl, err := transport.DialServer(socket)
		if err != nil {
			return nil, nil, err
		}
		context.AfterFunc(ctx, func() { conn.Close() })
		return conn, cl, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type attached struct {
		result Result
		err    error
	}
	done := make(chan attached, 1)
	go func() {
		result, err := Attach(ctx, tty, opts)
		done <- attached{result, err}
	}()

	waitFor(t, 5*time.Second, func() bool { return svc.connections() >= 2 })
	// Long enough for several more attempts if the second connection had been closed under the client.
	time.Sleep(10 * reconnectInterval)
	if got := dials.Load(); got != 2 {
		t.Errorf("dialled %d times, want 2: the connection made after the outage did not stay up", got)
	}

	if _, err := keys.Write([]byte{0x1c}); err != nil {
		t.Fatalf("writing the detach key: %v", err)
	}
	select {
	case got := <-done:
		want := attached{result: Result{Session: "t", Detached: true}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Attach() = %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Attach() did not return after the detach key was pressed")
	}
}

// Every connection an attachment makes names the same client, which is what lets the server drop a stream
// the client left behind when it reconnects. See serverv1.Open.client_instance.
func TestAReconnectNamesTheSameClient(t *testing.T) {
	dir, err := os.MkdirTemp("", "cmc")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")

	var svc stubService
	svc.handle = func(n int, srv serverv1.Server_AttachServer) error {
		if err := sendOpened(srv, "t", 0); err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		for {
			if _, err := srv.Recv(); err != nil {
				return err
			}
		}
	}
	serveStubOn(t, socket, &svc)

	tty, _, opts := outageAttachOpts(t, socket)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Attach(ctx, tty, opts)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, 5*time.Second, func() bool { return svc.connections() >= 2 })

	svc.mu.Lock()
	got := [2]string{svc.opens[0].GetClientInstance(), svc.opens[1].GetClientInstance()}
	svc.mu.Unlock()
	if got[0] == "" || got[0] != got[1] {
		t.Errorf("client_instance on each Open = %q, want one non-empty value on both", got)
	}
}

// A connected client sends the heartbeat its Open promises, while doing nothing else.
func TestAnIdleClientSendsHeartbeats(t *testing.T) {
	dir, err := os.MkdirTemp("", "cmc")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")

	beats := make(chan struct{}, 16)
	var svc stubService
	svc.handle = func(_ int, srv serverv1.Server_AttachServer) error {
		if err := sendOpened(srv, "t", 0); err != nil {
			return err
		}
		for {
			req, err := srv.Recv()
			if err != nil {
				return err
			}
			if req.GetHeartbeat() != nil {
				beats <- struct{}{}
			}
		}
	}
	serveStubOn(t, socket, &svc)

	tty, _, opts := outageAttachOpts(t, socket)
	opts.heartbeat = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Attach(ctx, tty, opts)
	}()
	defer func() {
		cancel()
		<-done
	}()

	for range 3 {
		select {
		case <-beats:
		case <-time.After(5 * time.Second):
			t.Fatal("no heartbeat arrived from an idle client")
		}
	}
	svc.mu.Lock()
	got := svc.opens[0].GetHeartbeatMs()
	svc.mu.Unlock()
	if got != 20 {
		t.Errorf("Open.heartbeat_ms = %d, want 20", got)
	}
}
