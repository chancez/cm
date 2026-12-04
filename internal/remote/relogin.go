package remote

// ExitCommand returns the command that ends the shared connection a dialing reaches, the plain one or the
// one its ControlKey names, with every session on it. ok is false when the dialing shares no connection.
//
// For a login that has changed on the far end. A master is one sshd login, and everything cm starts through
// it inherits that login's credentials: a server started by `cm server proxy --start` through a master
// opened before `usermod -aG docker` runs without docker, and so does every session it spawns, however long
// the master lives. An attached client keeps it alive indefinitely. Ending it is what makes the next command
// a fresh login.
//
// `ssh -O exit` rather than `-O stop`, which only stops accepting new sessions and leaves the old login
// serving the ones it has, including the holders that would otherwise keep it up for hours.
func (t Target) ExitCommand(d Dialing) (name string, args []string, ok bool) {
	path := t.ControlSocket(d)
	if path == "" {
		return "", nil, false
	}
	name, args = d.program()
	args = append(args, "-o", "BatchMode=yes", "-S", path, "-O", "exit")
	return name, t.hostArgs(args), true
}

// RestartCommand returns the command that runs `cm server restart` on the far end over a connection of its
// own, so the server it starts is a child of a fresh login rather than of whatever master is open.
//
// ControlPath=none whatever the dialing says, for the reason Dialing.Dedicated gives: without it the user's
// own ssh config may multiplex this through a master of theirs, which can be as old as one of cm's.
func (t Target) RestartCommand(d Dialing) (string, []string) {
	name, args := d.program()
	args = append(args, linkOptions()...)
	args = append(args, "-o", "ControlPath=none")
	args = append(t.hostArgs(args), "--", t.command(), "server", "restart")
	return name, args
}

// ControlSocket is the control socket of the shared connection a dialing reaches, empty when it shares none.
// So a caller can tell no master from one that refused to exit: ssh reports both as exit 255.
func (t Target) ControlSocket(d Dialing) string {
	if d.ControlPersist <= 0 {
		return ""
	}
	return t.controlPath(d.ControlDir, d.ControlKey)
}
