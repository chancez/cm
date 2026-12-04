package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/chancez/cm/internal/remote"
	"github.com/chancez/cm/internal/server"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// restartRemoteServer is `cm server restart` against a remote: the far server replaced by one started from a
// fresh login, so it and every session it starts from now on get the login as it is now.
//
// A plain restart through the shared connection would not do that. The server it starts is a child of the
// proxy, the proxy of the master's sshd, and the master is one login that an attached client keeps open
// indefinitely: a server restarted after `usermod -aG docker` came back 0.55s later through a master opened
// before it, without docker. So the masters go first and the restart runs over a connection of its own.
//
// Sessions already running keep the groups they started with, which nothing but root can change; the
// stale-login findings printed afterwards name them.
func (g *globals) restartRemoteServer(ctx context.Context, w io.Writer) error {
	d, err := g.remoteDialerFor(true)
	if err != nil {
		return err
	}
	if err := relogin(ctx, runSSH, d.target, d.masters(ctx), d.shared(), w); err != nil {
		return err
	}
	return reportStaleLogin(ctx, d, w)
}

// masters are the shared connections this machine may hold to the dialer's target: the plain one, and the
// one an attachment from this environment keys on its agent forwarding. An attachment from a shell whose
// ssh configuration or SSH_AUTH_SOCK differs keys a master this cannot name.
func (d *remoteDialer) masters(ctx context.Context) []remote.Dialing {
	shared := d.shared()
	out := []remote.Dialing{shared}
	if key, forwards, ok := d.agentKey(ctx, shared); ok && forwards {
		keyed := shared
		keyed.ControlKey = key
		out = append(out, keyed)
	}
	return out
}

// relogin ends each master in masters and then runs `cm server restart` on the far end over a dedicated
// connection, writing what it printed to w.
//
// Masters first, so that nothing racing the restart reaches the far end through an old login: an attached
// client reconnecting with --start, or a one-shot command, would otherwise start the replacement before the
// restart does, and the restart's own server would find the socket taken and exit. A master that is not
// there is the usual case and says nothing.
func relogin(
	ctx context.Context,
	run func(context.Context, string, ...string) ([]byte, error),
	target remote.Target,
	masters []remote.Dialing,
	restart remote.Dialing,
	w io.Writer,
) error {
	for _, m := range masters {
		name, args, ok := target.ExitCommand(m)
		if !ok {
			continue
		}
		out, err := run(ctx, name, args...)
		switch {
		case strings.Contains(string(out), "Control socket connect"):
		case err != nil:
			// Not fatal: the restart still comes from a fresh login, and only a racer through this master
			// could undo that.
			fmt.Fprintf(w, "warning: %v\n", sshError("closing the shared connection "+target.ControlSocket(m), out, err))
		default:
			fmt.Fprintf(w, "closed the shared connection %s\n", target.ControlSocket(m))
		}
	}

	name, args := target.RestartCommand(restart)
	out, err := run(ctx, name, args...)
	if err != nil {
		return sshError(fmt.Sprintf("restarting the server on %s", target.SSHHost()), out, err)
	}
	_, err = w.Write(out)
	return err
}

// reportStaleLogin prints the far server's stale-login findings, which after a restart are the sessions
// still running with the old login's groups, or the server itself when something started it first.
func reportStaleLogin(ctx context.Context, d *remoteDialer, w io.Writer) error {
	conn, cl, err := d.Dial(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	resp, err := cl.Doctor(ctx, &serverv1.DoctorRequest{})
	if err != nil {
		return err
	}
	return printStaleLogin(w, resp.GetFindings())
}

// printStaleLogin writes the stale-login findings, one per line, server first.
func printStaleLogin(w io.Writer, findings []*serverv1.Finding) error {
	var errs []error
	for _, f := range findings {
		if f.GetKind() != server.FindingStaleLogin {
			continue
		}
		who := "server"
		if f.GetSession() != "" {
			who = f.GetSession()
		}
		_, err := fmt.Fprintf(w, "%s: %s\n", who, f.GetDetail())
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
