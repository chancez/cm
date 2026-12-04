package main

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/chancez/cm/internal/cmlog"
	"github.com/chancez/cm/internal/config"
	"github.com/chancez/cm/internal/paths"
	"github.com/chancez/cm/internal/seqlog"
	"github.com/chancez/cm/internal/shim"
	"github.com/chancez/cm/internal/transport"
)

// newShimCommand builds the hidden shim subcommand.
//
// The server re-execs this; a human never types it. Suggestions are disabled so a
// malformed re-exec fails loudly instead of helpfully running something adjacent, and
// interspersed args are disabled so the argv the server constructs is parsed exactly as
// written.
func newShimCommand(g *globals) *cobra.Command {
	var (
		session         string
		sessionRef      string
		dir             string
		notice          string
		rows, cols      uint16
		xpixel, ypixel  uint16
		logBytes        int
		persistPath     string
		persistDir      string
		persistMaxLines int
		persistMaxBytes int64
	)
	cmd := &cobra.Command{
		Use:                "shim",
		Short:              "Internal: hold a session's pty",
		Hidden:             true,
		DisableSuggestions: true,
		// Everything after the flags is the command to run, so args are not restricted.
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateShimSession(session); err != nil {
				return err
			}
			dirs, err := g.dirs()
			if err != nil {
				return err
			}
			if err := dirs.Ensure(); err != nil {
				return err
			}
			cfg, err := g.config()
			if err != nil {
				return err
			}
			return runShim(cmd.Context(), dirs, cfg, shim.Config{
				Session:     session,
				SessionRef:  sessionRef,
				Command:     args,
				Dir:         dir,
				Notice:      notice,
				Rows:        rows,
				Cols:        cols,
				XPixel:      xpixel,
				YPixel:      ypixel,
				LogBytes:    logBytes,
				PersistPath: persistPath,
				PersistDir:  persistDir,
				PersistLimits: seqlog.FileLimits{
					MaxLines: persistMaxLines,
					MaxBytes: persistMaxBytes,
				},
			})
		},
	}
	cmd.Flags().SetInterspersed(false)
	f := cmd.Flags()
	f.StringVar(&session, "session", "", "session this shim serves, as the server identifies it")
	// Absent from an older server's argv, which is what makes the fallback in shim.Config.SessionRef the
	// compatible behavior rather than a convenience.
	f.StringVar(&sessionRef, "session-ref", "",
		"reference to export as CM_SESSION (defaults to --session unchanged)")
	f.StringVar(&dir, "dir", "", "working directory for the shell")
	f.StringVar(&notice, "notice", "", "text written to the terminal before the command starts")
	f.Uint16Var(&rows, "rows", 24, "initial window rows")
	f.Uint16Var(&cols, "cols", 80, "initial window columns")
	// Zero rather than a guessed default: pixels depend on the font the client renders with, so there is
	// no sensible fallback, and inventing one would tell a program the window is a size it is not.
	f.Uint16Var(&xpixel, "xpixel", 0, "initial window width in pixels (0 if unknown)")
	f.Uint16Var(&ypixel, "ypixel", 0, "initial window height in pixels (0 if unknown)")
	f.IntVar(&logBytes, "log-bytes", 0, "bytes of output to retain (0 for the default)")
	f.StringVar(&persistPath, "persist-path", "",
		"file to mirror output to, so the session survives this process")
	f.StringVar(&persistDir, "persist-dir", "",
		"directory to mirror output to as segments; wins over --persist-path")
	f.IntVar(&persistMaxLines, "persist-max-lines", 0,
		"lines to retain in the persisted log (0 for the default)")
	f.Int64Var(&persistMaxBytes, "persist-max-bytes", 0,
		"byte ceiling for the persisted log (0 for the default)")
	return cmd
}

// validateShimSession accepts what a server passes to name the session a shim serves.
//
// Either spelling, and rejecting a name is what made this worth its own function. A server passes its own
// idea of what identifies a session, and during an upgrade that server is the *previous* build: a shim is
// re-exec'd from the binary on disk, so a running old server spawns a new shim as soon as the binary is
// replaced. An older server passes a name.
//
// Requiring an ID therefore broke every session an old server created once the new binary was installed,
// and the failure landed nowhere near the cause. The shim exited before binding its socket, so the server
// waited its full ten seconds for a socket that would never appear and reported `shim for kitty.2 did not
// become ready: timed out after 10s`. Measured at 10.38s per attempt, against kitty splits, which name
// sessions kitty.N: the dot is what fails the ID rules, so names without one worked and hid it.
//
// Both are checked rather than neither, because this value becomes a path component: it is the traversal
// boundary, and the name rules are what guarded it before IDs existed.
func validateShimSession(session string) error {
	idErr := paths.ValidateSessionID(session)
	if idErr == nil {
		return nil
	}
	if paths.ValidateSessionName(session) == nil {
		return nil
	}
	// The ID error, since a current server passes an ID and that is the likelier mistake to be reading
	// about. A name that fails both is malformed under either set of rules anyway.
	return idErr
}

// runShim binds the socket, starts the session, and serves until the session ends.
//
// Binding before starting the shell means a shim that cannot claim its socket, because
// another already holds it, fails without having spawned anything.
func runShim(ctx context.Context, dirs paths.Dirs, appCfg *config.Config, cfg shim.Config) error {
	level, enabled, err := appCfg.Logging()
	if err != nil {
		return err
	}
	logger, closeLog, err := cmlog.New(cmlog.Options{
		Path:    dirs.ShimLog(cfg.Session),
		Level:   level,
		Enabled: enabled,
	})
	if err != nil {
		return err
	}
	defer closeLog.Close()
	// As in the server and the client: whatever ttrpc reports goes to this log rather than to a
	// descriptor cm did not choose.
	transport.LogTo(logger)

	socket := dirs.ShimSocket(cfg.Session)
	l, err := shim.Listen(socket)
	if err != nil {
		logger.Error("claiming shim socket failed", "socket", socket, "error", err)
		return err
	}
	// Serve closes the listener, which unlinks nothing, so remove the socket here.
	// Leaving it behind would make the session look alive to anyone scanning the
	// runtime directory.
	defer removeSocket(socket)

	session, err := shim.Start(cfg)
	if err != nil {
		l.Close()
		logger.Error("starting session failed", "session", cfg.Session, "error", err)
		return fmt.Errorf("starting session %s: %w", cfg.Session, err)
	}
	session.SetLogger(logger)
	defer serveDiagnostics(ctx, dirs, appCfg, cfg.Session, logger)()

	logger.Info("shim started",
		"session", cfg.Session, "pid", os.Getpid(), "shell_pid", session.ShellPID(),
		"persisting", cfg.PersistPath != "")

	serveErr := shim.Serve(ctx, l, shim.NewService(session))

	exited, code := session.Exited()
	logger.Info("shim exiting", "session", cfg.Session, "shell_exited", exited, "exit_code", code)
	return serveErr
}

// removeSocket unlinks the shim socket, ignoring the case where it is already gone.
func removeSocket(path string) {
	_ = os.Remove(path)
}
