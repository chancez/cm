package server

import (
	"sync/atomic"
	"time"

	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// heartbeatMisses is how many of a client's heartbeat intervals pass unheard before its attachment is
// dropped. Several rather than one, so a link that stalls for a moment, or a client busy for a second,
// costs nothing: at the client's 15s interval this is a minute.
const heartbeatMisses = 4

// heardStream records when its client last sent anything, which is what a heartbeat timeout measures.
// Anything counts, not only a Heartbeat: typing is as good a sign of life.
type heardStream struct {
	serverv1.Server_AttachServer
	last atomic.Int64
}

func newHeardStream(srv serverv1.Server_AttachServer) *heardStream {
	h := &heardStream{Server_AttachServer: srv}
	h.last.Store(time.Now().UnixNano())
	return h
}

func (h *heardStream) Recv() (*serverv1.AttachRequest, error) {
	req, err := h.Server_AttachServer.Recv()
	if err == nil {
		h.last.Store(time.Now().UnixNano())
	}
	return req, err
}

// lastHeard is when the client last sent something, or when the stream began.
func (h *heardStream) lastHeard() time.Time {
	return time.Unix(0, h.last.Load())
}

// watchHeartbeat calls drop once the client has been silent for heartbeatMisses intervals of every, and
// returns when it has or when stop closes.
//
// Its own goroutine rather than a case in the attach loop, because the case that matters is the one where
// that loop is stuck: blocked sending to a stream whose far end died, which a write notices only when TCP
// gives up. A client that dies without returning was otherwise never dropped at all, keeping its forwarded
// sockets and its share of the client count until the connection failed, hours later for an idle one.
func watchHeartbeat(lastHeard func() time.Time, every time.Duration, stop <-chan struct{}, drop func()) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			if now.Sub(lastHeard()) > heartbeatMisses*every {
				drop()
				return
			}
		}
	}
}
