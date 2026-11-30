package client

import "context"

// outageInput reads the terminal while there is no connection to deliver it to, so the detach key works
// during an outage.
//
// Without it a reconnecting client read nothing at all, and the detach key queued behind a server that was
// not coming back. A window attached to a remote host that had shut down could only be left by closing it
// or finding the client's pid and killing it.
//
// Everything other than the detach key is kept and handed back with terminalInput.unread on reconnect,
// rather than sent to the session as typing, because the attachment's own handling of a read is more than
// forwarding: it takes out the terminal's reply to cm's graphics probe and opens the overlay on the prefix
// key. Holding the reads in the channel had that property, and this keeps it.
type outageInput struct {
	in     *terminalInput
	detach keySet
	// backlog is everything read during this outage, in order.
	backlog []byte
	// detached is set once the detach key has been pressed.
	detached bool
}

// take records one read, reporting whether the detach key has now been pressed.
//
// Searched over the whole backlog rather than this read alone, so a CSI-encoded key split across two reads
// is still found.
func (o *outageInput) take(data []byte) bool {
	o.backlog = append(o.backlog, data...)
	if i, _, _ := o.detach.find(o.backlog); i >= 0 {
		o.detached = true
	}
	return o.detached
}

// during runs wait while reading the terminal, cancelling wait's context if the detach key is pressed, and
// reports whether it was.
//
// Around the dial as well as the sleep between attempts. A dial to a host that is down can take as long as
// ssh's ConnectTimeout or the proxy's banner timeout, and a key read only between attempts would wait that
// long to act.
//
// The reader goroutine has stopped by the time this returns, so the caller is again the only reader.
func (o *outageInput) during(ctx context.Context, wait func(context.Context)) bool {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan struct{})
	stopped := make(chan struct{})
	data := o.in.data
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case chunk, ok := <-data:
				if !ok {
					// Left for the attachment to act on, as it does for a closed input when connected.
					data = nil
					continue
				}
				if o.take(chunk) {
					cancel()
					return
				}
			}
		}
	}()

	wait(ctx)
	close(done)
	<-stopped
	return o.detached
}

// release hands what was read back to the terminal input, for the attachment that follows the outage.
func (o *outageInput) release() {
	o.in.unread(o.backlog)
	o.backlog = nil
}
