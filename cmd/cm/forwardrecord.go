package main

import (
	"io"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/chancez/cm/internal/remote"
)

// forwardRecord remembers, by local port, the forwards cm put on a shared connection, so `cm forward --cancel
// dev 8080` can cancel `8080:localhost:3000`.
//
// Needed because ssh cancels a forward only when given it exactly as it was added. Measured with OpenSSH
// 10.5: a forward added as 47050:localhost:22 is not cancelled by 47050:x:1, nor one added as
// 47051:localhost:22 by localhost:47051:localhost:22; each answers "port not forwarded" and exits 0. And ssh
// has no request that lists a master's forwards, so cm keeps its own list.
//
// A file beside the control socket, one forward per line in the full form, rewritten under an exclusive
// lock since several windows can add at once. Last write wins for a port, which is also what a master does
// with a port it can bind once. It can outlive the master, and a stale entry is harmless: a cancel through
// it finds no master, or a master without that forward, and says so.
//
// The zero value records nothing, which is what a sharedHold built by a test has.
type forwardRecord struct {
	path string
}

// recordFor returns the record for a target's shared connection, the zero record when there is none.
func recordFor(target remote.Target, d remote.Dialing) forwardRecord {
	path := target.SharedPath(d)
	if path == "" {
		return forwardRecord{}
	}
	return forwardRecord{path: path + ".forwards"}
}

// add records forwards, replacing any recorded for the same local ports.
func (r forwardRecord) add(fs []remote.LocalForward) error {
	return r.update(func(have []remote.LocalForward) []remote.LocalForward {
		have = slices.DeleteFunc(have, func(h remote.LocalForward) bool {
			return slices.ContainsFunc(fs, func(f remote.LocalForward) bool { return f.Port == h.Port })
		})
		return append(have, fs...)
	})
}

// remove forgets the forwards on these local ports.
func (r forwardRecord) remove(ports []int) error {
	return r.update(func(have []remote.LocalForward) []remote.LocalForward {
		return slices.DeleteFunc(have, func(h remote.LocalForward) bool { return slices.Contains(ports, h.Port) })
	})
}

// lookup returns the forward recorded for a local port.
func (r forwardRecord) lookup(port int) (remote.LocalForward, bool) {
	if r.path == "" {
		return remote.LocalForward{}, false
	}
	f, err := os.Open(r.path)
	if err != nil {
		return remote.LocalForward{}, false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		return remote.LocalForward{}, false
	}
	for _, h := range readForwards(f) {
		if h.Port == port {
			return h, true
		}
	}
	return remote.LocalForward{}, false
}

func (r forwardRecord) update(change func([]remote.LocalForward) []remote.LocalForward) error {
	if r.path == "" {
		return nil
	}
	f, err := os.OpenFile(r.path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	var sb strings.Builder
	for _, h := range change(readForwards(f)) {
		sb.WriteString(h.String() + "\n")
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	_, err = f.WriteAt([]byte(sb.String()), 0)
	return err
}

// readForwards reads a record, skipping any line that does not parse rather than failing the command that
// only wanted one entry from it.
func readForwards(f *os.File) []remote.LocalForward {
	data, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	var out []remote.LocalForward
	for line := range strings.Lines(string(data)) {
		if h, err := remote.ParseLocalForward(strings.TrimSpace(line)); err == nil {
			out = append(out, h)
		}
	}
	return out
}
