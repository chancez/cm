package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/chancez/cm/internal/cmlog"
	"github.com/chancez/cm/internal/config"
	"github.com/chancez/cm/internal/paths"
	"github.com/chancez/cm/internal/server"
	"github.com/chancez/cm/internal/sessionenv"
	"github.com/chancez/cm/internal/store"
	"github.com/chancez/cm/internal/transport"
	"github.com/chancez/cm/internal/vt"
	serverv1 "github.com/chancez/cm/proto/cm/server/v1"
)

// serverStartTimeout bounds how long a client waits for a server it just started.
const serverStartTimeout = 10 * time.Second

func newServerCommand(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the server in the foreground",
		Long: `Run the server in the foreground.

Normally there is no need to run this: a client starts a server automatically if
one is not already running. Running it explicitly is useful for watching logs and
for development.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			dirs, err := g.dirs()
			if err != nil {
				return err
			}
			cfg, err := g.config()
			if err != nil {
				return err
			}
			return runServer(cmd.Context(), dirs, cfg, true)
		},
	}
	cmd.AddCommand(newServerStopCommand(g))
	cmd.AddCommand(newServerRestartCommand(g))
	cmd.AddCommand(newServerProxyCommand(g))
	cmd.AddCommand(newServerSpawnCommand(g))
	return cmd
}

// newServerProxyCommand builds `cm server proxy`, the far end of a client on another machine.
//
// It forwards one connection between its own standard input and output and this machine's server socket,
// so `ssh host cm server proxy` is a dialable cm server. That the transport is a program rather than a
// socket is invisible to both ends: see transport.DialCommand.
//
// A cm subcommand rather than `ssh -L` forwarding the socket, and the difference is not stylistic. A
// forward is established before anything runs on the remote, so nothing there can start a server, and it
// needs the remote's socket path, which costs a round trip to learn. This runs on the remote, so it knows
// its own paths and can start its own server.
//
// Hidden because nobody types it: it is what `--remote` runs, and its stdout is a protocol rather than
// anything to read.
func newServerProxyCommand(g *globals) *cobra.Command {
	var start, reportAgent bool

	cmd := &cobra.Command{
		Use:   "proxy",
		Short: "Forward a connection on stdin and stdout to this machine's server",
		Long: `Forward a connection on stdin and stdout to this machine's server.

For a cm client on another machine, which runs this over ssh and speaks to the
server behind it. Not useful to run by hand: stdout carries a protocol.`,
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			dirs, err := g.dirs()
			if err != nil {
				return err
			}
			agent := ""
			if reportAgent {
				agent = os.Getenv("SSH_AUTH_SOCK")
			}
			return runServerProxy(cmd.Context(), dirs, os.Stdin, os.Stdout, start, agent)
		},
	}
	// Off by default, because starting a server is a decision with a policy behind it and that policy
	// lives in the client: it waits out a quiet period before trying, and leaves a server that was stopped
	// on purpose stopped, neither of which this end can see. A proxy that always started one would defeat
	// `cm server stop` on the remote from any window that happened to reconnect.
	//
	// Set for a first connection, where it is what "creating one if needed" means, and left off for the
	// reconnects an outage produces.
	cmd.Flags().BoolVar(&start, "start", false,
		"start a server if none is running, instead of failing")
	// Name this process's SSH_AUTH_SOCK in the banner, which is the agent ssh forwarded for this connection.
	//
	// Asked for through its variable, CM_REPORT_AGENT, rather than the flag, and that is the reason it can
	// be asked for at all. A client sends `env CM_REPORT_AGENT=1 cm server proxy`: a proxy predating this
	// ignores a variable it has never heard of, where it would refuse an unknown flag and fail the
	// connection. And it is off unless asked, because a client predating it reads the extra field as part of
	// the version and refuses a banner longer than it expects. See transport.ProxyBanner.
	cmd.Flags().BoolVar(&reportAgent, "report-agent", false,
		"name this connection's forwarded ssh agent in the banner")
	return cmd
}

// runServerProxy forwards one connection between a remote client and this machine's server.
func runServerProxy(
	ctx context.Context,
	dirs paths.Dirs,
	in io.Reader,
	out io.Writer,
	start bool,
	agent string,
) error {
	conn, err := dialServerSocket(ctx, dirs, start)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Written only now that there is a server behind it, because that is what the banner claims. The
	// dialer treats it as the moment the connection became usable, so announcing any earlier would report
	// a server that might not exist. See transport.ProxyBanner.
	if _, err := io.WriteString(out, transport.ProxyBanner(transport.Proxy{
		Version: paths.Version(),
		Agent:   agent,
	})); err != nil {
		return fmt.Errorf("announcing this proxy: %w", err)
	}

	toServer := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, in)
		// Half-closed rather than closed, so what the server has already written still reaches the client.
		// A detach is the client saying goodbye and the acknowledgement of it is on the way back.
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		toServer <- err
	}()

	// This direction decides when the proxy is over: the server closing its side is the end of the
	// conversation, whether it came from a detach or from the server shutting down.
	if _, err := io.Copy(out, conn); err != nil {
		return fmt.Errorf("forwarding to the client: %w", err)
	}
	// Read without blocking rather than waited for. That goroutine is parked in a read on stdin that only
	// the client closing will end, and there is nothing left to forward anyway, but an error it already
	// hit is still worth reporting.
	select {
	case err := <-toServer:
		if err != nil {
			return fmt.Errorf("forwarding to the server: %w", err)
		}
	default:
	}
	return nil
}

// dialServerSocket connects to this machine's server socket, optionally starting one.
//
// A raw connection rather than the typed client every other command gets, because a proxy forwards bytes
// and never decodes a message: the RPC is between the two ends it sits between.
func dialServerSocket(ctx context.Context, dirs paths.Dirs, start bool) (net.Conn, error) {
	conn, err := net.Dial("unix", dirs.ServerSocket())
	if err == nil {
		return conn, nil
	}
	if !start {
		// Named as a remote fact, since this message is read on the *other* machine, where "no server is
		// running" would sound like the local one.
		return nil, fmt.Errorf("no cm server is running on %s: %w", hostnameOrUnknown(), err)
	}

	if err := ensureServer(ctx, dirs); err != nil {
		return nil, err
	}
	conn, err = net.Dial("unix", dirs.ServerSocket())
	if err != nil {
		return nil, fmt.Errorf("connecting to server: %w", err)
	}
	return conn, nil
}

// hostnameOrUnknown names this machine for a message that will be read somewhere else.
func hostnameOrUnknown() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "this host"
}

func newServerRestartCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "Replace the running server, leaving sessions running",
		Long: `Stop the server and start a new one. Sessions keep running.

This is what an upgrade looks like. Each session's shim owns its pty, so the shell
is untouched: the new server adopts every session, and an attached client
reconnects on its own without anything being typed.

No process hand-off is involved, and none is needed. Stopping and starting takes a
few tens of milliseconds, well inside the window a client will wait through, and
the shim holding the pty means there are no file descriptors to pass.

What this adds over running stop and then a command yourself is waiting for the old
server to release its socket. Without the wait a restart still works, measured
repeatedly and even with shutdown deliberately slowed, because a new server refuses
to bind while something answers and the start path retries for ten seconds. The wait
makes that deterministic rather than dependent on a retry loop absorbing it.

Starts a server even if none was running, since the caller wants one running
afterwards either way.

The new server inherits the environment of the shell that runs this, and that is
what a session falls back to for anything its own client does not supply. It does
not inherit anything describing a terminal or a session: a server drops those on
startup, since it holds them for whichever shell happened to start it and every
session would otherwise pick them up.

With --remote, the remote server is replaced by one started from a fresh ssh login,
for a change to the remote user's login such as a new group: cm's shared ssh
connections to the host are closed first, since a server started through one
inherits the login that opened it, and the restart runs over a connection of its
own. Sessions keep the groups they started with; the ones that differ from a fresh
login are listed afterwards, as 'cm doctor' on the host reports them.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if g.remote != "" {
				return g.restartRemoteServer(cmd.Context(), os.Stdout)
			}
			dirs, err := g.dirs()
			if err != nil {
				return err
			}

			if err := restartServer(cmd.Context(), dirs); err != nil {
				return err
			}
			fmt.Fprintln(os.Stdout, "server restarted")
			return nil
		},
	}
}

// serverGoneTimeout bounds how long a restart waits for the old server to release its socket.
//
// Generous relative to the few tens of milliseconds a shutdown takes, because the cost of being wrong is
// asymmetric: waiting a moment longer is invisible, while giving up early leaves no server running at all.
const serverGoneTimeout = 10 * time.Second

// waitServerGone blocks until nothing answers on the server socket.
//
// Dialing rather than watching for the file to disappear. A socket file can outlive the process that bound it,
// so its presence says nothing; whether a connection is accepted is the only reliable signal that the old
// server has actually let go.
func waitServerGone(ctx context.Context, dirs paths.Dirs) error {
	deadline := time.Now().Add(serverGoneTimeout)
	for {
		conn, err := net.Dial("unix", dirs.ServerSocket())
		if err != nil {
			return nil
		}
		conn.Close()

		if time.Now().After(deadline) {
			return fmt.Errorf("the running server did not stop within %s", serverGoneTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func newServerStopCommand(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the server, leaving sessions running",
		Long: `Stop the server. Sessions keep running.

Each session's shim owns its pty, so a server exiting leaves every session intact
and the next server adopts them. That is how an upgrade works: stop the old server,
and the next command starts a new one that picks the sessions back up.

Attached clients wait rather than replace it. A client whose server *dies* starts
one, since a window frozen over a live shell recovers no other way, but a stop is
recorded and honored: that is what makes it safe to stop the server while restoring
a database snapshot or running one in the foreground. Windows say so on screen
instead of freezing silently.

Honored for two minutes, after which a client with a session on screen starts one
anyway. An upgrade that died between stopping the old server and starting the new
one would otherwise leave every window waiting for a server nobody will start.

Use 'cm kill' to end sessions themselves.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Dialed rather than connected, which is what the comment here always said and what the code did
			// not do: connectServer starts one, so `cm server stop` with nothing running started a server in
			// order to stop it. Locally that was invisible. Against a remote it would be an ssh, a server
			// spawned on another machine, and a shutdown, to satisfy a request that was already true.
			//
			// "No server is running" is the state the caller asked for rather than an error.
			conn, cl, err := g.dial(cmd.Context())
			if err != nil {
				fmt.Fprintln(os.Stderr, "no server is running")
				return nil
			}
			defer conn.Close()

			// Same race as in restart above: the reply can lose to the connection closing, and that means
			// the shutdown happened rather than that it failed.
			if _, err := cl.Shutdown(cmd.Context(), &serverv1.ShutdownRequest{}); err != nil &&
				!transport.IsClosed(err) {
				return err
			}
			return nil
		},
	}
}

func runServer(ctx context.Context, dirs paths.Dirs, cfg *config.Config, foreground bool) error {
	if err := dirs.Ensure(); err != nil {
		return err
	}

	level, enabled, err := cfg.Logging()
	if err != nil {
		return err
	}
	logger, closeLog, err := cmlog.New(cmlog.Options{
		Path:    dirs.ServerLog(),
		Level:   level,
		Enabled: enabled,
		// A server run in the foreground is being watched, so send it to both.
		Stderr: foreground,
	})
	if err != nil {
		return err
	}
	defer closeLog.Close()
	// ttrpc's own diagnostics belong in this log. A dropped shim subscription says "ttrpc: stream
	// buffer full" here and nowhere else, and its absence is what made the same failure take a day to
	// place.
	transport.LogTo(logger)

	// Warned rather than refused, and logged before anything else can fail: a setting this build does not
	// know is the most likely reason a server that used to start no longer does, and it is invisible
	// otherwise. Refusing is what this used to do, and `cm upgrade` turned it into an outage, since the
	// old server is stopped first. See config.UnknownSettings.
	if unknown := cfg.UnknownSettings(); len(unknown) > 0 {
		logger.Warn("ignoring settings this build does not know",
			"file", cfg.Path(), "settings", strings.Join(unknown, " "))
	}

	// Bind before opening the database so a second server exits immediately rather than
	// touching shared state.
	l, socketInode, err := server.Listen(dirs.ServerSocket())
	if err != nil {
		return err
	}
	// No explicit os.Remove of the socket path here.
	//
	// Go's *net.UnixListener already unlinks the path it bound when it is closed, so removing it by
	// name is redundant, and worse than redundant: it deletes whatever is at that path *now*, which
	// after a restart is the next server's socket. A client would then start a server, see it log
	// "server starting" and adopt sessions, and still fail with "server did not become ready",
	// because the socket it was waiting for had been unlinked by the server that just exited.
	//
	// Reproduced by stopping and starting a server repeatedly: it failed within a few iterations.

	logger.Info("server starting", "pid", os.Getpid(), "socket", dirs.ServerSocket())
	defer serveDiagnostics(ctx, dirs, cfg, "server", logger)()

	// A server that is up means no stop is in effect, whoever asked for the last one. Removed here rather
	// than by whatever started this process, so a server run by hand clears it too, and so the marker can
	// never outlive the condition it describes: see paths.ServerStopped.
	if err := os.Remove(dirs.ServerStopped()); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Not fatal. The cost of a marker left behind is that clients will not start a replacement for
		// this server if it dies, which is worth a line rather than a refusal to serve.
		logger.Warn("could not clear the server-stopped marker", "error", err)
	}

	// A server keeps only an allow-list of its own environment, because every shim inherits it and the
	// creating client's values are layered *over* that: a name the client does not have is never
	// overwritten, so it reaches the shell. See sessionenv.ServerKeep for the two incidents, an SSH login's
	// SSH_CLIENT and a claude session's CLAUDECODE, each reaching every session created afterwards.
	//
	// Dropped from this process rather than filtered when spawning a shim, which covers the same leak
	// through `cm server` started by hand, and makes `ps eww` on the server tell the truth. Nothing here
	// wants the rest: the server has no terminal of its own and belongs to no session.
	//
	// Logged because this is invisible otherwise. Diagnosing it took reading the server's own environment
	// out of ps, since no log line and no `cm` command reported what a session had inherited or from where.
	// Names only: the values are the started-from process's, and can be credentials.
	if dropped := sessionenv.ServerDrops(os.Environ()); len(dropped) > 0 {
		for _, name := range dropped {
			if err := os.Unsetenv(name); err != nil {
				// Worth reporting rather than ignoring: leaving one behind is the whole bug, and the
				// server carries on either way.
				logger.Warn("could not drop an inherited variable", "var", name, "error", err)
			}
		}
		logger.Info("dropped variables inherited from the process that started this server",
			"vars", strings.Join(dropped, " "))
	}

	st, err := store.Open(ctx, dirs.Database())
	if err != nil {
		l.Close()
		return err
	}
	defer st.Close()

	mgr, err := server.NewManager(dirs, st, terminalFactory(cfg))
	if err != nil {
		l.Close()
		return err
	}
	mgr.SetLogger(logger)
	// For `cm doctor`: a server autostarted by a client a GUI app launched can resolve another file, and
	// [persist] lives in it. See checkConfigMismatch.
	mgr.SetConfigPath(cfg.Path())
	// Recorded so the server can notice that its own socket path stops referring to it, which is what
	// happens when the runtime directory is deleted underneath it: it keeps listening on an inode nothing can
	// name while every later command starts a second server.
	mgr.SetServerSocketInode(socketInode)
	resizePolicy, err := cfg.Resize()
	if err != nil {
		l.Close()
		return err
	}
	mgr.SetResizePolicy(server.ResizePolicy(resizePolicy))

	// Always installed, even when persistence is disabled. The policy carries two separable things:
	// which sessions save output, and how long finished records are kept. Only the first is what
	// persist.enabled means, and gating the whole policy on it left the manager with no expiry at all,
	// so a default install kept every finished session forever.
	//
	// Matches already returns false for every name when persistence is off, so nothing is persisted
	// either way.
	policy, err := persistPolicy(cfg)
	if err != nil {
		l.Close()
		return err
	}
	mgr.SetPersistPolicy(policy)

	idle, busy, err := cfg.ClosePolicy()
	if err != nil {
		l.Close()
		return err
	}
	mgr.SetClosePolicy(server.ClosePolicy{KillIdle: idle == "kill", KillBusy: busy == "kill"})

	// Set separately from the persist policy, and deliberately not part of it: a shim log is written for
	// every session regardless of whether its output is persisted, so folding this into a policy that
	// persistence configures would tie it to an unrelated setting.
	shimLogRetention, err := cfg.KeepShimLogsFor()
	if err != nil {
		l.Close()
		return err
	}
	mgr.SetShimLogRetention(shimLogRetention)

	// Set here rather than in the persist policy for the same reason: a snapshot is taken whenever the
	// schema moves, whatever any session is configured to do.
	dbBackupRetention, err := cfg.KeepDatabaseBackupsFor()
	if err != nil {
		l.Close()
		return err
	}
	mgr.SetDatabaseBackupRetention(dbBackupRetention)

	// Adopt sessions whose shims survived a previous server before accepting clients, so a
	// client that reconnects immediately finds its session already present.
	if err := mgr.Reconcile(ctx); err != nil {
		l.Close()
		return err
	}

	// Expire on startup and then periodically. Startup is when a reboot's accumulation is visible,
	// and the ticker covers a server that stays up for weeks.
	//
	// Not gated on persistence being enabled. That setting decides whether a session *saves output*,
	// which is a different question from whether finished session records are cleaned up: every
	// session that ends leaves a row regardless, so gating this meant a default install accumulated
	// them forever and `cm list` filled with every command ever run.
	if _, err := mgr.ExpireDeadSessions(ctx, time.Now()); err != nil {
		// Not fatal: failing to clean up is worth reporting but not worth refusing to serve.
		logger.Warn("expiring sessions failed", "error", err)
	}
	go expirePeriodically(ctx, mgr, logger)
	// Prune shim logs on the same schedule-plus-startup shape as expiry, for the same reason: startup is
	// when a reboot's accumulation is visible, and the ticker covers a server that stays up for weeks.
	// A server that only pruned at startup would never prune on this machine, where one has been up long
	// enough to accumulate 202 of these files.
	if _, err := mgr.PruneShimLogs(ctx, time.Now()); err != nil {
		logger.Warn("pruning shim logs failed", "error", err)
	}
	go pruneShimLogsPeriodically(ctx, mgr, logger)
	// Pre-migration snapshots go on the same sweep as the shim logs rather than getting a third ticker.
	// Both walk files against a retention measured in days, and nothing is waiting on either. Startup
	// matters here too, since the machine may have been off for the week that expired them.
	if _, err := mgr.ExpireDatabaseBackups(time.Now()); err != nil {
		logger.Warn("expiring database snapshots failed", "error", err)
	}
	// Notice if this server's own socket path stops referring to it, and say so in the log.
	//
	// Needed because such a server cannot be asked: its socket is unlinked, so no client can name it, and
	// `cm doctor` reaches the replacement server instead and reports nothing wrong. The log is shared through
	// the state directory, which survives the deletion, so this is the one channel that still works.
	go watchOwnSocket(ctx, mgr)

	// Serving is over when the context is cancelled, which is what both a Shutdown RPC and a signal do, so
	// a clean return here means this server was asked to stop rather than having died. That is the
	// distinction clients need: a crash leaves windows frozen over live shells and nothing but a client can
	// recover it, while a stop has to stay stopped, since restoring a database snapshot and running a
	// server in the foreground both require that nothing starts one behind your back.
	//
	// Written after Serve returns rather than in the Shutdown handler, so a signal counts the same as the
	// RPC and neither has to remember to do it. A process that is killed outright writes nothing, which is
	// exactly right: nobody asked it to stop.
	serveErr := server.Serve(ctx, l, server.NewService(mgr))
	// Closing leaves the path, so a server whose socket was replaced cannot delete the replacement's.
	if err := server.RemoveSocketIfOurs(dirs.ServerSocket(), socketInode); err != nil {
		logger.Warn("removing the server socket failed", "error", err)
	}
	if serveErr == nil {
		if err := os.WriteFile(dirs.ServerStopped(), nil, 0o600); err != nil {
			// Advisory, so a failure here costs a client starting a server that was meant to stay stopped,
			// not correctness.
			logger.Warn("could not record that this server was stopped on purpose", "error", err)
		}
	}
	return serveErr
}

// withServer runs fn against a server, starting one if needed.
//
// Auto-starting is what lets the user never think about a server: attaching to a session
// works whether or not one is running. The started server is detached from this process so
// it outlives the command that spawned it.
//
// Takes the globals rather than a directory because *which* server is a property of the invocation, not of
// a path: with --remote the directories belong to the machine at the far end, and are resolved by the cm
// running there. Every command that only needed directories in order to reach a server therefore no longer
// resolves them at all.
func withServer(
	ctx context.Context,
	g *globals,
	fn func(context.Context, serverv1.ServerClient) error,
) error {
	conn, cl, err := g.connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(ctx, cl)
}

// connect opens a connection to whichever server this invocation named.
func (g *globals) connect(ctx context.Context) (transport.Conn, serverv1.ServerClient, error) {
	d, err := g.remoteDialerFor(false)
	if err != nil {
		return nil, nil, err
	}
	if d != nil {
		// A one-shot command, so this dialer's only Dial is its first and carries --start: the same
		// "create one if needed" every local command gets from connectServer.
		return d.Dial(ctx)
	}

	dirs, err := g.dirs()
	if err != nil {
		return nil, nil, err
	}
	return connectServer(ctx, dirs)
}

// dial opens a connection to whichever server this invocation named, without starting one.
//
// For the commands that must not bring a server into being: a report describing one, and a request to stop
// one. Remotely the distinction is the same one `cm server proxy --start` draws, so it costs nothing extra
// here.
func (g *globals) dial(ctx context.Context) (transport.Conn, serverv1.ServerClient, error) {
	d, err := g.remoteDialerFor(true)
	if err != nil {
		return nil, nil, err
	}
	if d != nil {
		return d.Dial(ctx)
	}

	dirs, err := g.dirs()
	if err != nil {
		return nil, nil, err
	}
	return dialServer(dirs)
}

// dialServer connects to a running server without starting one.
//
// Used by completion, which runs on every tab press: a stray keystroke must not launch a daemon, and
// if none is running there is nothing to complete.
func dialServer(dirs paths.Dirs) (transport.Conn, serverv1.ServerClient, error) {
	return transport.DialServer(dirs.ServerSocket())
}

func connectServer(ctx context.Context, dirs paths.Dirs) (transport.Conn, serverv1.ServerClient, error) {
	if conn, cl, err := dialServer(dirs); err == nil {
		return conn, cl, nil
	}

	if err := ensureServer(ctx, dirs); err != nil {
		return nil, nil, err
	}

	conn, cl, err := dialServer(dirs)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to server: %w", err)
	}
	return conn, cl, nil
}

// ensureServer starts a server and waits for it to accept connections.
//
// Losing the race to start one is not an error: whoever won is serving, which is all the
// caller needs. That is why readiness is a poll on the socket rather than a check on the
// spawned process.
func ensureServer(ctx context.Context, dirs paths.Dirs) error {
	if err := dirs.Ensure(); err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolving own path to start a server: %w", err)
	}

	// How the process comes into being is per platform: see startServer. What the caller sees is the
	// same either way, a socket that starts answering.
	done, err := startServer(exe, dirs, startUnderLaunchd())
	if err != nil {
		return err
	}
	defer done()

	began := time.Now()
	notice := &startNotice{w: os.Stderr, began: began}
	deadline := began.Add(serverStartTimeout)
	for {
		if conn, err := net.Dial("unix", dirs.ServerSocket()); err == nil {
			conn.Close()
			notice.ready(time.Now())
			return nil
		}
		now := time.Now()
		if now.After(deadline) {
			return serverStartError(dirs)
		}
		notice.waiting(now)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// startUnderLaunchd reports whether [server] launchd asks for the server to be started through launchd.
//
// Read from the file the server itself will read, which --config does not reach, so the two cannot disagree
// about which file is in effect. A config that fails to load starts the server the default way, since the
// server then exits naming the error and the client shows what it said.
func startUnderLaunchd() bool {
	cfg, err := config.LoadDefault()
	if err != nil {
		return false
	}
	return cfg.Server.Launchd
}

// serverArgs is the argv after the executable for a server against dirs, with sub naming the command.
func serverArgs(dirs paths.Dirs, sub ...string) []string {
	return append([]string{"--runtime-dir", dirs.Runtime, "--state-dir", dirs.State}, sub...)
}

// spawnServer starts a server as a detached child of this process and returns without waiting for it.
//
// env is the server's environment, or nil for this process's own.
func spawnServer(exe string, dirs paths.Dirs, env []string) error {
	cmd := exec.Command(exe, serverArgs(dirs, "server")...)
	cmd.Env = env
	cmd.SysProcAttr = newDetachedSysProcAttr()
	// Detach stdio: inheriting the client's terminal would tie the server's lifetime to a
	// window, and its output would scribble over the session.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil

	// Except stderr, which goes to a file, because discarding it made every way a server can fail to
	// start look identical. A server that cannot open its database exits with a message naming exactly
	// what is wrong, and that message went to /dev/null, so the user was told "server did not become
	// ready within 10s" and had to know to run `cm server` in the foreground to learn anything. The
	// rollback case makes this concrete: an older build meeting a database a newer one migrated says so
	// precisely, and said it where nobody could see.
	//
	// A file rather than a pipe. A pipe needs a reader for as long as the server lives, and this client
	// exits in seconds, after which the server would take EPIPE on anything it wrote.
	if errFile, ferr := os.Create(dirs.ServerStartErr()); ferr == nil {
		defer errFile.Close()
		cmd.Stderr = errFile
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting server: %w", err)
	}
	// Release rather than wait: the server outlives this command by design.
	go func() { _ = cmd.Wait() }()
	return nil
}

// serverStartQuiet is how long a start is given before it is mentioned at all.
//
// Above what a start costs, so the common case stays silent. Measured on this machine: `cm list` against a
// running server takes 23ms, and the same command starting one takes 37ms, so the start itself is about
// 13ms. This is twenty times that.
//
// Below what a person will sit through without wondering. The gap between the two is the whole point of
// this: an upgrade that could not start its replacement printed nothing for ten seconds and then failed,
// which reads as a hang rather than as a wait, and the failing case is the one where the old server has
// already been stopped.
const serverStartQuiet = 300 * time.Millisecond

// serverStartNoticeInterval is how often to repeat that the wait is still going.
//
// Matched to nothing in the protocol; it is a pace a person reads as progress rather than as a stuck
// terminal. Five lines at most, since serverStartTimeout bounds the whole wait at ten seconds.
const serverStartNoticeInterval = 2 * time.Second

// startNotice reports a server start that is taking long enough to wonder about.
//
// To stderr, so a script reading stdout is unaffected, and shaped like the client's outageState: quiet
// for the common case, one line once it is worth mentioning, a periodic reminder after that, and a
// closing line only if something was said. Announcing the end unconditionally would put a line in front
// of every command that starts a server.
//
// The clock is passed in rather than read here so a test can drive the whole sequence without sleeping.
type startNotice struct {
	w     io.Writer
	began time.Time
	// said is whether anything has been printed yet, which is what makes the ready line conditional.
	said bool
	// last is when the reminder last fired.
	last time.Time
}

// waiting reports that the server is not up yet, at most once per interval.
func (n *startNotice) waiting(now time.Time) {
	if !n.said {
		if now.Sub(n.began) < serverStartQuiet {
			return
		}
		fmt.Fprintf(n.w, "%s: waiting for the server to start...\n", paths.Name)
		n.said, n.last = true, now
		return
	}
	if now.Sub(n.last) < serverStartNoticeInterval {
		return
	}
	fmt.Fprintf(n.w, "%s: still waiting for the server, %s of %s\n",
		paths.Name, shortDuration(now.Sub(n.began)), serverStartTimeout)
	n.last = now
}

// ready closes out a wait that was mentioned, and says nothing about one that was not.
func (n *startNotice) ready(now time.Time) {
	if !n.said {
		return
	}
	fmt.Fprintf(n.w, "%s: server ready after %s\n", paths.Name, shortDuration(now.Sub(n.began)))
}

// shortDuration trims a duration to something a person reads, since the full nanoseconds are noise here.
func shortDuration(d time.Duration) time.Duration { return d.Round(100 * time.Millisecond) }

// expireInterval is how often dead sessions are swept while the server runs.
//
// A minute rather than an hour. Persisted-session expiry is measured in days and would be happy with
// any interval, but sessions that saved no output are forgotten within minutes, and an hourly sweep
// would leave every short command sitting in `cm list` until the next tick. The sweep is a query
// over a small table, so this still keeps an idle server idle.
const expireInterval = time.Minute

// expirePeriodically sweeps dead sessions until the context is cancelled.
func expirePeriodically(ctx context.Context, mgr *server.Manager, logger *slog.Logger) {
	t := time.NewTicker(expireInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := mgr.ExpireDeadSessions(ctx, time.Now()); err != nil {
				logger.Warn("expiring sessions failed", "error", err)
			}
		}
	}
}

// pruneInterval is how often exited shims' logs are swept while the server runs.
//
// An hour rather than the minute expiry uses, because the two sweeps cost different amounts and are chasing
// different deadlines. Expiry is a query over a small table and has to be prompt, since a session that saved
// no output is forgotten within minutes. This one stats and reads every file in the shim log directory,
// which was 202 files on a real install, against a retention measured in days. Nothing is waiting on it.
const pruneInterval = time.Hour

// pruneShimLogsPeriodically sweeps exited shims' logs until the context is cancelled.
func pruneShimLogsPeriodically(ctx context.Context, mgr *server.Manager, logger *slog.Logger) {
	t := time.NewTicker(pruneInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := mgr.PruneShimLogs(ctx, time.Now()); err != nil {
				logger.Warn("pruning shim logs failed", "error", err)
			}
			if _, err := mgr.ExpireDatabaseBackups(time.Now()); err != nil {
				logger.Warn("expiring database snapshots failed", "error", err)
			}
		}
	}
}

// socketWatchInterval is how often a server checks that its own socket path still names it.
//
// The same order as the expiry sweep, and for the same reason: the condition can arise at any time, and the
// check is a single stat, so polling it costs an idle server nothing.
const socketWatchInterval = time.Minute

// watchOwnSocket logs when this server becomes unreachable, until the context is cancelled.
func watchOwnSocket(ctx context.Context, mgr *server.Manager) {
	interval := socketWatchInterval
	// Shortened only in a build with the test hooks compiled in. A test creates the condition deliberately and
	// then waits for it to be noticed, which a minute's interval makes impractical.
	if d, ok := paths.SocketWatchIntervalOverride(); ok {
		interval = d
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			mgr.LogIfUnreachable()
		}
	}
}

// persistPolicy translates configuration into the policy the manager uses.
//
// Kept here rather than in the manager so the manager, and its tests, do not depend on the config
// package or on a file existing.
func persistPolicy(cfg *config.Config) (*server.PersistPolicy, error) {
	mode, err := cfg.RestoreMode()
	if err != nil {
		return nil, err
	}
	expire, err := cfg.ExpireAfter()
	if err != nil {
		return nil, err
	}

	forget, err := cfg.ForgetUnpersistedAfter()
	if err != nil {
		return nil, err
	}

	return &server.PersistPolicy{
		Matches:                cfg.PersistsSession,
		Limits:                 cfg.PersistLimits(),
		OnRestore:              server.RestoreAction(mode),
		CommandIsSafeToRerun:   cfg.CommandIsSafeToRerun,
		ExpireAfter:            expire,
		ForgetUnpersistedAfter: forget,
	}, nil
}

// terminalFactory builds the function the manager uses to create terminal models.
//
// This is where cgo enters the server. Passing it in means the manager, and its tests, do not
// depend on the emulator.
//
// Always returns a factory: cgo is required, so the emulator is always present. The manager still accepts a
// nil one, which is what its own tests use.
func terminalFactory(cfg *config.Config) server.NewTerminalFunc {
	scrollback := cfg.ScrollbackLimit()
	return func(rows, cols uint16) (server.Terminal, error) {
		return vt.NewSessionTerminal(rows, cols, scrollback)
	}
}

// serverStartError explains a server that never came up, using whatever it said on its way out.
//
// The captured stderr rather than a bare timeout, because the two failures a user hits here are not
// timeouts at all: a database from a newer build, and a runtime directory it cannot write. Both exit
// immediately with a specific message, and reporting the deadline instead described the symptom while
// discarding the cause.
func serverStartError(dirs paths.Dirs) error {
	timeout := "server did not become ready within " + serverStartTimeout.String()

	out, err := os.ReadFile(dirs.ServerStartErr())
	if err == nil {
		if said := strings.TrimSpace(string(out)); said != "" {
			// The whole of it. It is a handful of lines at most, and truncating the one thing that
			// explains the failure to keep the error short would be the wrong trade.
			return fmt.Errorf("%s: %s", timeout, said)
		}
	}
	// Nothing said, which is the case where the server is merely slow, or was killed before it could
	// write. Naming the command that shows the rest is the only useful thing left to add.
	return fmt.Errorf("%s; run `%s server` to see why", timeout, paths.Name)
}

// restartServer replaces a running server, leaving its sessions running.
//
// Shared with `cm upgrade` rather than duplicated, because the ordering below is the part that took
// measuring and a second copy would drift from it.
func restartServer(ctx context.Context, dirs paths.Dirs) error {
	// Stop only if one is there. A restart with nothing running is a start, not an error.
	if conn, cl, cerr := connectServer(ctx, dirs); cerr == nil {
		_, serr := cl.Shutdown(ctx, &serverv1.ShutdownRequest{})
		conn.Close()
		// A closed connection is what a successful shutdown looks like from here, not a failure.
		// Shutdown replies before the server has finished stopping because the reply travels over the
		// connection that stopping closes, so a caller that loses that race sees the socket close instead
		// of an answer. Reporting it made `cm server restart` exit 1 after a restart that worked, on CI
		// runners slow enough to lose the race.
		if serr != nil && !transport.IsClosed(serr) {
			return fmt.Errorf("stopping the running server: %w", serr)
		}
		// Waited on so the start below is not racing the shutdown.
		//
		// Not strictly required, and the comment said it was until it was measured: without this a restart
		// still succeeded 15 times out of 15, and still succeeded with shutdown slowed by 300ms on purpose.
		// The reason is that a new server refuses to bind while something answers on the socket, and
		// ensureServer retries for ten seconds, so a lost race is absorbed rather than reported.
		//
		// Kept because absorbing a race is not the same as not having one: the recovery costs a startup
		// attempt and depends on a timeout being generous. Waiting is a few milliseconds and makes the
		// ordering explicit.
		if err := waitServerGone(ctx, dirs); err != nil {
			return err
		}
	}

	// ensureServer re-execs this binary, which reads the config itself, so nothing has to be passed
	// through here.
	return ensureServer(ctx, dirs)
}
