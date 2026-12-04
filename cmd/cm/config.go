package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/chancez/cm/internal/client"
	"github.com/chancez/cm/internal/config"
	"github.com/chancez/cm/internal/keymap"
	"github.com/chancez/cm/internal/paths"
	"github.com/chancez/cm/internal/remote"
)

func newConfigCommand(g *globals) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "config",
		Short: "Print the effective configuration",
		Long: `Print the configuration ` + paths.Name + ` is actually using.

Resolved rather than echoed: every value is what the running code would read,
with defaults applied, so a setting left out of the file shows the value in
effect rather than a blank. That is the question worth answering, since a
mistyped setting and an absent one look identical in a file.

Where each value came from is shown too. Directories resolve through flag, then
environment, then file, then default, and knowing which one won is usually the
whole reason for asking.

Reports where the file was looked for even when there is none, which is the
first thing to check when a setting appears to do nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfig(cmd, g, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON instead of text")
	return cmd
}

// configJSON is the JSON shape of the effective configuration.
type configJSON struct {
	// File is where the config was read from, or looked for.
	File       string `json:"file"`
	FileExists bool   `json:"file_exists"`
	// Files is every file read, in the order applied: file, then each conf.d drop-in. See config.LoadDefault.
	Files []string `json:"files"`

	RuntimeDir string `json:"runtime_dir"`
	StateDir   string `json:"state_dir"`
	// Sources records how the directories were resolved, since that is the part with precedence.
	Sources map[string]string `json:"sources"`

	ScrollbackLines int    `json:"scrollback_lines"`
	ResizePolicy    string `json:"resize_policy"`
	DetachKey       string `json:"detach_key"`
	PrefixKey       string `json:"prefix_key"`
	// ScrollbackPager is the command the overlay would run, resolved, and PagerSource is which of the four
	// places it came from.
	ScrollbackPager string `json:"scrollback_pager"`
	PagerSource     string `json:"scrollback_pager_source"`
	OverlayBar      string `json:"overlay_bar"`
	OverlayBody     string `json:"overlay_body"`
	OverlaySelected string `json:"overlay_selected"`
	LogLevel        string `json:"log_level"`
	LogEnabled      bool   `json:"log_enabled"`
	RestoreMode     string `json:"restore_mode"`
	ExpireAfter     string `json:"expire_after"`
	ForgetAfter     string `json:"forget_unpersisted_after"`
	// ShimLogRetention is reported like the other retention settings, since "my setting does nothing" is
	// the question this command exists to answer, and a value that cannot be read back cannot be checked.
	ShimLogRetention string `json:"shim_log_retention"`
	// DatabaseBackupRetention, for the same reason: a snapshot is what a rollback needs, so how long one
	// survives is worth being able to read back before finding out by needing it.
	DatabaseBackupRetention string `json:"database_backup_retention"`
	// RebindReplaces, because "my setting does nothing" is the question this command answers, and a
	// default that ends a session is one worth being able to read back.
	RebindReplaces bool `json:"rebind_replaces"`
	DebugPprof     bool `json:"debug_pprof"`
	// The window, or "off", so a reader sees in one field whether a dump would work and what it covers.
	DebugFlightRecorder string   `json:"debug_flight_recorder"`
	EnvCapture          []string `json:"env_capture"`
	// The remote settings, reported for the same reason the retentions are: "my setting does nothing" is what
	// this command answers, and a connection shared for a minute by default is a process the user did not
	// start, so being able to read back whether it is on matters.
	// What a closed window does to an idle and to a busy session, since one setting of each ends sessions.
	CloseIdle               string `json:"close_idle"`
	CloseBusy               string `json:"close_busy"`
	RemoteSSHCommand        string `json:"remote_ssh_command"`
	RemoteConnectionPersist string `json:"remote_connection_persist"`
	// The name a qualified reference spells for this machine, and the remotes known by name, resolved: an
	// empty table shows the alias it stands for, and each host the ssh settings it actually gets.
	RemoteLocalName string             `json:"remote_local_name"`
	RemoteHosts     []configRemoteJSON `json:"remote_hosts"`
	// UnknownSettings are settings in the file this build does not know, which everything else ignores
	// with a warning. Empty on a healthy install.
	UnknownSettings []string `json:"unknown_settings"`
	// KeyProblems are bindings in [keys] that were not usable, which `cm keys` prints in full.
	KeyProblems []string `json:"key_problems"`
}

// configRemoteJSON is one [remote.hosts] entry as `cm config` reports it.
type configRemoteJSON struct {
	Name              string `json:"name"`
	Address           string `json:"address"`
	SSHCommand        string `json:"ssh_command"`
	ConnectionPersist string `json:"connection_persist"`
	// LocalForwards are spelled in full, the way `cm forward --cancel` has to name them.
	LocalForwards []string `json:"local_forwards"`
}

func runConfig(cmd *cobra.Command, g *globals, asJSON bool) error {
	path, err := config.DefaultPath()
	if err != nil {
		return err
	}
	if g.configPath != "" {
		path = g.configPath
	}

	cfg, err := g.config()
	if err != nil {
		return err
	}
	dirs, err := g.dirs()
	if err != nil {
		return err
	}
	// The origin of the built-in resolution, which only paths knows: XDG_RUNTIME_DIR and XDG_STATE_HOME both
	// produce an absolute path, so a directory they chose is indistinguishable from the default once resolved.
	_, origin, err := paths.DefaultWithOrigin()
	if err != nil {
		return err
	}

	remotePersist, err := cfg.RemoteConnectionPersist()
	if err != nil {
		return err
	}
	localName, err := cfg.LocalName()
	if err != nil {
		return err
	}
	remotes, err := cfg.Remotes()
	if err != nil {
		return err
	}
	remoteHosts := make([]configRemoteJSON, 0, len(remotes))
	for _, r := range remotes {
		forwards := make([]string, 0, len(r.LocalForwards))
		for _, f := range r.LocalForwards {
			forwards = append(forwards, f.String())
		}
		remoteHosts = append(remoteHosts, configRemoteJSON{
			Name:              r.Name,
			Address:           r.Target.String(),
			SSHCommand:        remoteSSHCommandOrDefault(r.SSHCommand),
			ConnectionPersist: persistOrOff(r.ConnectionPersist),
			LocalForwards:     forwards,
		})
	}
	flightWindow, err := cfg.FlightWindow()
	if err != nil {
		return err
	}
	closeIdle, closeBusy, err := cfg.ClosePolicy()
	if err != nil {
		return err
	}

	// Read through the accessors rather than the struct fields, so what is printed is what the rest of the
	// program sees: the fields hold what the file said, which for anything unset is the zero value.
	level, logEnabled, err := cfg.Logging()
	if err != nil {
		return err
	}
	resize, err := cfg.Resize()
	if err != nil {
		return err
	}
	restore, err := cfg.RestoreMode()
	if err != nil {
		return err
	}
	expire, err := cfg.ExpireAfter()
	if err != nil {
		return err
	}
	forget, err := cfg.ForgetUnpersistedAfter()
	if err != nil {
		return err
	}
	dbBackupRetention, err := cfg.KeepDatabaseBackupsFor()
	if err != nil {
		return err
	}
	shimLogRetention, err := cfg.KeepShimLogsFor()
	if err != nil {
		return err
	}

	// Whichever spelling the file used, since [keys.session] and detach_key set the same thing. Joined
	// rather than printed as a list, because this report is one value per line and a key list is the one
	// setting that can hold several. `cm keys` is where the whole table is.
	detach := join(orElse(cfg.DetachKeys(), client.DefaultDetachKey))
	prefix := join(orElse(cfg.PrefixKeys(), client.DefaultPrefixKey))

	// Only the count and the problems here. Forty bindings would bury the rest of this report, and the
	// question they answer is "what does this key do", which is `cm keys`.
	var keyProblems []string
	for _, ctx := range []keymap.Context{keymap.Overlay, keymap.TUI} {
		_, problems := cfg.Keymap(ctx)
		for _, p := range problems {
			keyProblems = append(keyProblems, p.String())
		}
	}

	pager, pagerSource := pagerCommand(os.Getenv, cfg.Scrollback.Pager)

	_, fileErr := os.Stat(path)
	out := configJSON{
		File:       path,
		FileExists: fileErr == nil,
		Files:      cfg.Files(),
		RuntimeDir: dirs.Runtime,
		StateDir:   dirs.State,
		Sources: map[string]string{
			"runtime_dir": dirSource(cmd, "runtime-dir", cfg.RuntimeDir, origin.Runtime),
			"state_dir":   dirSource(cmd, "state-dir", cfg.StateDir, origin.State),
		},
		ScrollbackLines: cfg.ScrollbackLimit(),
		ResizePolicy:    resize,
		DetachKey:       detach,
		PrefixKey:       prefix,
		ScrollbackPager: pager,
		PagerSource:     pagerSource,
		OverlayBar:      styleOr(cfg.Overlay.Bar, client.DefaultBarStyle),
		OverlayBody:     styleOr(cfg.Overlay.Body, client.DefaultBodyStyle),
		OverlaySelected: styleOr(cfg.Overlay.Selected, client.DefaultSelectedStyle),
		LogLevel:        strings.ToLower(level.String()),
		LogEnabled:      logEnabled,
		RestoreMode:     string(restore),
		ExpireAfter:     expire.String(),
		ForgetAfter:     forget.String(),
		// Spelled "never" rather than "0s" when pruning is off, since zero here means "keep every shim log"
		// rather than "prune immediately", and "0s" reads as the second.
		ShimLogRetention: durationOrNever(shimLogRetention),
		// Also "never" rather than "0s" when disabled, where zero means "keep every snapshot".
		DatabaseBackupRetention: durationOrNever(dbBackupRetention),
		RebindReplaces:          cfg.RebindReplaces,
		DebugPprof:              cfg.Debug.Pprof,
		DebugFlightRecorder:     persistOrOff(flightWindow),
		EnvCapture:              cfg.EnvPatterns(),
		// Through the accessor, so what is printed is what a remote connection actually uses, including the
		// default a blank setting means. "off" rather than "0s" for no sharing, because that is the question
		// being answered.
		CloseIdle:               closeIdle,
		CloseBusy:               closeBusy,
		RemoteSSHCommand:        remoteSSHCommandOrDefault(cfg.Remote.SSHCommand),
		RemoteConnectionPersist: persistOrOff(remotePersist),
		RemoteLocalName:         localName,
		RemoteHosts:             remoteHosts,
		UnknownSettings:         cfg.UnknownSettings(),
		KeyProblems:             keyProblems,
	}
	if out.Files == nil {
		out.Files = []string{}
	}
	if out.UnknownSettings == nil {
		// An empty array rather than null, so a script can iterate unconditionally.
		out.UnknownSettings = []string{}
	}
	if out.KeyProblems == nil {
		out.KeyProblems = []string{}
	}

	if asJSON {
		if err := writeJSON(os.Stdout, out); err != nil {
			return err
		}
		return configProblemsError(out)
	}

	fmt.Fprintf(os.Stdout, "file                      %s", out.File)
	if !out.FileExists {
		// Said explicitly, because "my setting does nothing" is nearly always a file that is not where cm
		// looks, and a path printed without this reads as confirmation that it was read.
		fmt.Fprint(os.Stdout, " (does not exist; defaults in use)")
	}
	fmt.Fprintln(os.Stdout)
	for _, f := range out.Files {
		if f != out.File {
			fmt.Fprintf(os.Stdout, "drop-in                   %s\n", f)
		}
	}

	fmt.Fprintf(os.Stdout, "runtime_dir               %s (%s)\n", out.RuntimeDir, out.Sources["runtime_dir"])
	fmt.Fprintf(os.Stdout, "state_dir                 %s (%s)\n", out.StateDir, out.Sources["state_dir"])
	fmt.Fprintf(os.Stdout, "scrollback.lines          %d\n", out.ScrollbackLines)
	fmt.Fprintf(os.Stdout, "resize_policy             %s\n", out.ResizePolicy)
	fmt.Fprintf(os.Stdout, "detach_key                %s\n", out.DetachKey)
	fmt.Fprintf(os.Stdout, "prefix_key                %s\n", out.PrefixKey)
	fmt.Fprintf(os.Stdout, "scrollback.pager          %s (%s)\n", out.ScrollbackPager, out.PagerSource)
	fmt.Fprintf(os.Stdout, "overlay.bar               %s\n", out.OverlayBar)
	fmt.Fprintf(os.Stdout, "overlay.body              %s\n", out.OverlayBody)
	fmt.Fprintf(os.Stdout, "overlay.selected          %s\n", out.OverlaySelected)
	if out.LogEnabled {
		fmt.Fprintf(os.Stdout, "log_level                 %s\n", out.LogLevel)
	} else {
		fmt.Fprintln(os.Stdout, "log_level                 off")
	}
	fmt.Fprintf(os.Stdout, "restore_mode              %s\n", out.RestoreMode)
	fmt.Fprintf(os.Stdout, "expire_after              %s\n", out.ExpireAfter)
	fmt.Fprintf(os.Stdout, "forget_unpersisted_after  %s\n", out.ForgetAfter)
	fmt.Fprintf(os.Stdout, "shim_log_retention        %s\n", out.ShimLogRetention)
	fmt.Fprintf(os.Stdout, "database_backup_retention %s\n", out.DatabaseBackupRetention)
	fmt.Fprintf(os.Stdout, "rebind_replaces           %t\n", out.RebindReplaces)
	fmt.Fprintf(os.Stdout, "debug.pprof               %t\n", out.DebugPprof)
	fmt.Fprintf(os.Stdout, "debug.flight_recorder     %s\n", out.DebugFlightRecorder)
	fmt.Fprintf(os.Stdout, "close.idle                %s\n", out.CloseIdle)
	fmt.Fprintf(os.Stdout, "close.busy                %s\n", out.CloseBusy)
	fmt.Fprintf(os.Stdout, "remote.ssh_command        %s\n", out.RemoteSSHCommand)
	fmt.Fprintf(os.Stdout, "remote.connection_persist %s\n", out.RemoteConnectionPersist)
	fmt.Fprintf(os.Stdout, "remote.local_name         %s\n", out.RemoteLocalName)
	for _, h := range out.RemoteHosts {
		fmt.Fprintf(os.Stdout, "remote.hosts.%s %s (%s, sharing %s)\n", h.Name, h.Address, h.SSHCommand, h.ConnectionPersist)
		if len(h.LocalForwards) > 0 {
			fmt.Fprintf(os.Stdout, "remote.hosts.%s.local_forwards %s\n", h.Name, strings.Join(h.LocalForwards, " "))
		}
	}
	fmt.Fprintf(os.Stdout, "env capture               %s\n", strings.Join(out.EnvCapture, " "))
	if len(out.UnknownSettings) > 0 {
		// In the report rather than on stderr, next to the values that are in effect, since the whole
		// report is what a reader is scanning to find the setting that is not doing anything.
		fmt.Fprintf(os.Stdout, "unknown settings          %s (ignored by this build: a typo, or a setting from another build)\n",
			strings.Join(out.UnknownSettings, " "))
	}
	for _, p := range out.KeyProblems {
		// One line each rather than a joined list, since each names a setting and says what to write
		// instead, and `cm keys` is where the bindings that did work are.
		fmt.Fprintf(os.Stdout, "key problem               %s\n", p)
	}
	return configProblemsError(out)
}

// orElse names the built-in key when the config sets none, so the report never has a blank where a live key
// is: an unset setting and a key that does nothing look identical in a file, which is what this command
// exists to tell apart.
func orElse(keys []string, fallback string) []string {
	if len(keys) > 0 {
		return keys
	}
	return []string{fallback}
}

// configProblemsError fails on anything this report found that a person has to fix.
//
// Both kinds land here for the same reason: a setting that does nothing is indistinguishable from one
// that is absent, and this is the command someone runs to tell them apart. Everything that holds a shell
// up carries on regardless. See config.UnknownSettings.
func configProblemsError(out configJSON) error {
	if err := unknownSettingsError(out.UnknownSettings); err != nil {
		return err
	}
	if len(out.KeyProblems) > 0 {
		return &exitCodeError{code: 1, reported: true}
	}
	return nil
}

// unknownSettingsError fails when the file names settings this build does not know.
//
// This is the one command that still fails on them. Everything that holds a shell up warns and carries
// on, for the reason config.UnknownSettings gives, which leaves nothing to answer "why does my setting
// do nothing" -- the question this command exists for.
//
// After the report rather than instead of it, since the rest of the output is what says which values are
// actually in effect, and the report already names them. Hence reported: no second message.
func unknownSettingsError(unknown []string) error {
	if len(unknown) == 0 {
		return nil
	}
	return &exitCodeError{code: 1, reported: true}
}

// durationOrNever renders a retention period, naming the disabled case rather than printing zero.
//
// Zero means "keep forever" for shim log pruning, which is the opposite of what "0s" suggests, and a
// diagnostic that reads as the opposite of the behavior is worse than one that says nothing.
func durationOrNever(d time.Duration) string {
	if d <= 0 {
		return "never (pruning disabled)"
	}
	return d.String()
}

// dirSource names where a directory setting came from.
//
// Reported because the precedence is the interesting part: a flag beats the environment, which beats the
// file, which beats the default. When cm is looking in an unexpected place, this is the line that says why.
//
// The distinction between a flag and an environment variable comes from bindEnv, which records what it
// filled. It cannot be recovered afterwards: bindEnv fills unset flags by calling Flags().Set, which marks
// them Changed, so a flag passed on the command line and one taken from the environment look identical.
//
// An earlier version inferred it by checking whether the variable was set, which reported the environment as
// the source even when a flag had overridden it -- the value was right and the explanation was wrong, which
// for a command whose entire job is explaining where values come from is the worst kind of bug.
func dirSource(cmd *cobra.Command, flagName, fileVal, fallback string) string {
	if envName, ok := filledFromEnv[flagName]; ok {
		return "$" + envName
	}
	if f := cmd.Flags().Lookup(flagName); f != nil && f.Changed {
		return "flag"
	}
	if fileVal != "" {
		return "config file"
	}
	// Whatever paths resolved it to: an XDG variable, or the built-in default. Reporting "default"
	// unconditionally here was wrong for anyone with XDG_STATE_HOME set, which is the same class of mistake as
	// conflating a flag with an environment variable -- a right value with a wrong explanation.
	return fallback
}

// remoteSSHCommandOrDefault names the command a remote connection runs, for a report.
func remoteSSHCommandOrDefault(configured string) string {
	if configured == "" {
		return remote.Scheme
	}
	return configured
}

// persistOrOff renders how long a shared connection is kept, saying "off" rather than "0s".
//
// The zero means "do not share", which is a different statement from "share for no time at all", and a
// report that printed 0s would leave the reader to work that out.
func persistOrOff(d time.Duration) string {
	if d <= 0 {
		return "off"
	}
	return d.String()
}
