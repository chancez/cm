package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/chancez/cm/internal/remote"
)

func newForwardCommand(g *globals) *cobra.Command {
	var cancel bool
	cmd := &cobra.Command{
		Use:   "forward HOST PORT[:[HOST:]HOSTPORT]...",
		Short: "make ports on a remote host reachable on this machine",
		Long: `Forward ports on a remote host to this machine's localhost, the way ssh -L does.

HOST is a name from [remote.hosts] or an address, as --remote takes. A bare PORT forwards that port on
the host's own localhost to the same port here; PORT:HOSTPORT forwards the host's HOSTPORT to PORT here;
PORT:HOST:HOSTPORT names another host as the remote side resolves it. With --cancel, a bare PORT
cancels whatever cm forwarded to that port here, however it was spelled.

  cm forward dev 3000                    # dev's localhost:3000 at localhost:3000
  cm forward dev 8080:3000               # dev's localhost:3000 at localhost:8080
  cm forward dev 5433:db.internal:5432   # db.internal:5432, as dev resolves it, at localhost:5433

The forward lives on cm's shared ssh connection to HOST, which every client attached to HOST from this
machine keeps open: it lasts while any of them is attached, and for remote.connection_persist after the
last one detaches. Ports a host always needs belong in its local_forwards instead.`,
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: completeRemoteNames(g),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The host as an argument rather than --remote, since it is what the command is about. Both is
			// allowed only when they agree, so a CM_REMOTE exported in this shell cannot quietly win.
			if g.remote != "" && g.remote != args[0] {
				return fmt.Errorf("--remote %s and host %s disagree; name the host once", g.remote, args[0])
			}
			g.remote = args[0]

			d, err := g.remoteDialerFor(true)
			if err != nil {
				return err
			}
			rec := recordFor(d.target, d.shared())
			if cancel {
				forwards, err := cancelSpecs(args[1:], rec)
				if err != nil {
					return err
				}
				return cancelForwards(cmd.Context(), runSSH, d.target, d.shared(), rec, forwards)
			}
			forwards := make([]remote.LocalForward, 0, len(args)-1)
			for _, spec := range args[1:] {
				f, err := remote.ParseLocalForward(spec)
				if err != nil {
					return err
				}
				forwards = append(forwards, f)
			}
			if err := addForwards(cmd.Context(), runSSH, d.target, d.shared(), rec, forwards); err != nil {
				return err
			}
			printForwards(os.Stdout, args[0], forwards)
			return nil
		},
	}
	cmd.Flags().BoolVar(&cancel, "cancel", false,
		"remove the forwards instead; a bare PORT is whatever cm forwarded to that local port")
	return cmd
}

// errNoSharing is a forward asked of a host whose connections are not shared, where it has nowhere to live.
var errNoSharing = errors.New("forwards live on the shared ssh connection, and remote.connection_persist = 0 turns it off for this host")

// addForwards opens the shared connection if it is not open and asks it for each forward, trying all of them
// and reporting every one that failed.
func addForwards(
	ctx context.Context,
	run func(context.Context, string, ...string) ([]byte, error),
	target remote.Target,
	d remote.Dialing,
	rec forwardRecord,
	forwards []remote.LocalForward,
) error {
	name, args, ok := target.OpenCommand(d)
	if !ok {
		return errNoSharing
	}
	if out, err := run(ctx, name, args...); err != nil {
		return sshError(fmt.Sprintf("connecting to %s", target.SSHHost()), out, err)
	}
	var errs []error
	var added []remote.LocalForward
	for _, f := range forwards {
		name, args, _ := target.ForwardCommand(d, f)
		if out, err := run(ctx, name, args...); err != nil {
			errs = append(errs, sshError(fmt.Sprintf("forwarding %s", f), out, err))
			continue
		}
		added = append(added, f)
	}
	if err := rec.add(added); err != nil {
		errs = append(errs, fmt.Errorf("recording forwards for --cancel: %w", err))
	}
	return errors.Join(errs...)
}

// cancelSpecs reads what --cancel was given. A bare port is the forward recorded for that local port, so
// `--cancel dev 8080` cancels `8080:localhost:3000`; with none recorded it is the same port on the host,
// which is what the bare port meant when it was added. Anything longer is read as written.
func cancelSpecs(specs []string, rec forwardRecord) ([]remote.LocalForward, error) {
	out := make([]remote.LocalForward, 0, len(specs))
	for _, spec := range specs {
		f, err := remote.ParseLocalForward(spec)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(spec, ":") {
			if recorded, ok := rec.lookup(f.Port); ok {
				f = recorded
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// cancelForwards removes forwards from the shared connection.
//
// A cancel of a forward the master does not have exits 0 and says so only on stderr, so the output decides.
// No master at all is ssh's "Control socket connect" error, reported as nothing to cancel rather than as a
// connection problem.
//
// One forward per command, like adding, so each failure names its forward and the rest are still cancelled.
func cancelForwards(
	ctx context.Context,
	run func(context.Context, string, ...string) ([]byte, error),
	target remote.Target,
	d remote.Dialing,
	rec forwardRecord,
	forwards []remote.LocalForward,
) error {
	var errs []error
	var cancelled []int
	for _, f := range forwards {
		name, args, ok := target.CancelCommand(d, []remote.LocalForward{f})
		if !ok {
			return errNoSharing
		}
		out, err := run(ctx, name, args...)
		switch {
		case strings.Contains(string(out), "Control socket connect"):
			return fmt.Errorf("no shared connection to %s is open, so nothing is forwarded", target.SSHHost())
		case err != nil || strings.Contains(string(out), "failed"):
			errs = append(errs, sshError(fmt.Sprintf("cancelling %s", f), out, err))
		default:
			cancelled = append(cancelled, f.Port)
		}
	}
	if err := rec.remove(cancelled); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// sshError is a failed ssh command, with what ssh said, which is where the reason is.
func sshError(doing string, out []byte, err error) error {
	if said := sshSaid(out); said != "" {
		return fmt.Errorf("%s: %s", doing, said)
	}
	if err == nil {
		err = errors.New("failed")
	}
	return fmt.Errorf("%s: %w", doing, err)
}

func printForwards(w io.Writer, host string, forwards []remote.LocalForward) {
	for _, f := range forwards {
		fmt.Fprintf(w, "localhost:%d -> %s %s:%d\n", f.Port, host, f.Host, f.HostPort)
	}
}
