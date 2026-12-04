package remote

import (
	"fmt"
	"strconv"
	"strings"
)

// LocalForward is one `ssh -L` forward: a port on this machine that reaches a host and port as the far end
// resolves them.
//
// The opposite of Forward in every way that matters. The listener is on this machine and the person using it
// is at this machine, so nothing about it follows a session's driver and the server never hears of it. And a
// port binds once per machine, so it lives on the shared connection rather than on an attachment's own: a
// per-attachment -L binds for the first window, fails quietly for the rest, and goes away when the first
// window closes while the others are still open.
type LocalForward struct {
	// Port is the port on this machine, bound on the loopback addresses as ssh does without GatewayPorts.
	Port int
	// Host is the host connections go to, resolved on the far end: localhost there is the remote itself.
	Host string
	// HostPort is the port on Host.
	HostPort int
}

// ParseLocalForward reads a forward as config and `cm forward` spell it: a bare port, which forwards the
// same port on the far end's localhost; port:hostport, a different port there; or ssh's own
// port:host:hostport.
//
// No bind address. Without GatewayPorts ssh binds loopback whatever it is given, and anything wider is an
// open port on whatever network the laptop is on, which deserves a line of ssh config written on purpose.
func ParseLocalForward(s string) (LocalForward, error) {
	parts := strings.Split(s, ":")
	switch len(parts) {
	case 1:
		port, err := parsePort(parts[0])
		if err != nil {
			return LocalForward{}, fmt.Errorf("forward %q: %w", s, err)
		}
		return LocalForward{Port: port, Host: "localhost", HostPort: port}, nil
	case 2:
		// Not ssh's syntax, where two parts are bind_address:port. Here a bind address is refused anyway, so
		// the two-part form is free for the common case of a different port on the far end's own localhost.
		port, err := parsePort(parts[0])
		if err != nil {
			return LocalForward{}, fmt.Errorf("forward %q: %w", s, err)
		}
		hostPort, err := parsePort(parts[1])
		if err != nil {
			return LocalForward{}, fmt.Errorf("forward %q: %w", s, err)
		}
		return LocalForward{Port: port, Host: "localhost", HostPort: hostPort}, nil
	case 3:
		port, err := parsePort(parts[0])
		if err != nil {
			return LocalForward{}, fmt.Errorf("forward %q: %w", s, err)
		}
		hostPort, err := parsePort(parts[2])
		if err != nil {
			return LocalForward{}, fmt.Errorf("forward %q: %w", s, err)
		}
		if parts[1] == "" {
			return LocalForward{}, fmt.Errorf("forward %q: no host", s)
		}
		return LocalForward{Port: port, Host: parts[1], HostPort: hostPort}, nil
	default:
		return LocalForward{}, fmt.Errorf("forward %q: want PORT, PORT:HOSTPORT or PORT:HOST:HOSTPORT", s)
	}
}

func parsePort(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n > 65535 {
		return 0, fmt.Errorf("%q is not a valid port", s)
	}
	return n, nil
}

// String renders the forward as ssh's -L takes it, always in full.
//
// Always in full because a cancel must spell a forward the way it was added: ssh matches the two as
// written, so a forward added as `3000` from config and cancelled as `3000:localhost:3000` from the command
// line has to be the same string both times.
func (f LocalForward) String() string {
	return fmt.Sprintf("%d:%s:%d", f.Port, f.Host, f.HostPort)
}

// SharedPath is the control socket of the connection to this target that cm's commands share, empty when
// the dialing shares none.
//
// That connection, and not an attachment's own, is where local forwards live: it is the one connection per
// target per machine. An attachment may be on a keyed or a dedicated connection (see Dialing.ControlKey and
// Dialing.Forwards), so the shared one does not necessarily exist while windows are open; HoldCommand is
// what keeps it.
func (t Target) SharedPath(d Dialing) string {
	if d.ControlPersist <= 0 {
		return ""
	}
	return t.controlPath(d.ControlDir, "")
}

// OpenCommand returns the command that makes sure the shared connection is open, for the commands below that
// need one to talk to. ok is false when the dialing shares no connection.
//
// A session running `true` through ControlMaster=auto: with no master it becomes one and stays for
// ControlPersist, and with one it is a session that ends at once. Carrying no forwards is what makes it safe
// to race. Two of these, or one and any other cm command, can start together, which is exactly what a
// terminal restoring a dozen windows does, and the ones that lose run unshared: six started together against
// one host, five printed "ControlSocket ... already exists, disabling multiplexing". Unshared, `true` exits and
// costs nothing. A loser carrying -L would bind the ports on a connection of its own instead, which then
// ends with whichever window started it while every other window is still open.
func (t Target) OpenCommand(d Dialing) (name string, args []string, ok bool) {
	path := t.SharedPath(d)
	if path == "" {
		return "", nil, false
	}
	name, args = d.program()
	args = append(args, linkOptions()...)
	args = append(args,
		"-o", "ControlMaster=auto",
		"-o", "ControlPath="+path,
		"-o", fmt.Sprintf("ControlPersist=%d", int(d.ControlPersist.Seconds())),
	)
	return name, append(t.hostArgs(args), "--", "true"), true
}

// HoldCommand returns the command that keeps the shared connection open for as long as it runs. ok is false
// when the dialing shares no connection.
//
// A session running `cat`, held open by whoever holds its stdin. ssh keeps a master while it has a session
// and for ControlPersist after the last one, so one of these per attachment keeps the master, and every
// forward on it, alive while any window to the host is open, and the forwards go away ControlPersist after
// the last one closes. `-N` cannot do this: through a master, OpenSSH 10.5 ignores it and opens a login
// shell, and as the command that opens the master it returns as soon as the master is backgrounded.
//
// ControlMaster=no, so a holder never becomes the master. OpenCommand does that. With no master to join,
// which is a master that died since, ssh makes a connection of its own, and that is harmless only because a
// holder carries no forwards.
func (t Target) HoldCommand(d Dialing) (name string, args []string, ok bool) {
	path := t.SharedPath(d)
	if path == "" {
		return "", nil, false
	}
	name, args = d.program()
	args = append(args, linkOptions()...)
	args = append(args, "-o", "ControlMaster=no", "-o", "ControlPath="+path)
	return name, append(t.hostArgs(args), "--", "cat"), true
}

// ForwardCommand returns the command that adds a forward to the shared connection. ok is false when the
// dialing shares no connection.
//
// `ssh -O forward`, which asks a running master and never connects on its own, so it cannot leave a port
// bound on a connection nothing keeps. One forward per command, because a master that refuses one stops the
// command there and the forwards after it are never asked for. Measured with OpenSSH 10.5: a port taken on
// this machine exits 255 with "Port forwarding failed", a forward the master already has succeeds, and no
// master exits 255.
func (t Target) ForwardCommand(d Dialing, f LocalForward) (name string, args []string, ok bool) {
	return t.controlCommand(d, "forward", []LocalForward{f})
}

// CancelCommand returns the command that removes forwards from the shared connection. ok is false when the
// dialing shares no connection.
//
// Its exit status says less than it looks like it does: cancelling a forward the master does not have exits
// 0 having printed "port not forwarded", so a caller reads stderr for the failure.
func (t Target) CancelCommand(d Dialing, forwards []LocalForward) (name string, args []string, ok bool) {
	return t.controlCommand(d, "cancel", forwards)
}

// controlCommand is an `ssh -O` request to the shared connection's master.
func (t Target) controlCommand(d Dialing, op string, forwards []LocalForward) (string, []string, bool) {
	path := t.SharedPath(d)
	if path == "" {
		return "", nil, false
	}
	name, args := d.program()
	args = append(args, "-o", "BatchMode=yes", "-S", path, "-O", op)
	for _, f := range forwards {
		args = append(args, "-L", f.String())
	}
	return name, t.hostArgs(args), true
}

// hostArgs appends the port, if any, and the host.
func (t Target) hostArgs(args []string) []string {
	if t.Port != 0 {
		args = append(args, "-p", strconv.Itoa(t.Port))
	}
	return append(args, t.SSHHost())
}
