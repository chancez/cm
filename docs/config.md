# Configuration

Configuration is optional. cm works with no file, and every setting has a default that suits the
common case.

The file is TOML, read from `$XDG_CONFIG_HOME/cm/cm.toml` if that is set, otherwise the platform's
config directory (`~/.config/cm/cm.toml` on Linux, `~/Library/Application Support/cm/cm.toml` on
macOS). On macOS, `~/.config/cm/cm.toml` is read when the platform directory has no file. Override with
`--config` or `$CM_CONFIG`. Run `cm config` to see which path is in use.

Every `*.toml` in a `conf.d` directory beside that file is read after it, in name order, each overriding
what came before: `~/.config/cm/conf.d/local.toml`. That is for a `cm.toml` shared between machines through
dotfiles, with each machine's own settings in a file the shared copy does not have, such as
`remote.local_name` or a server's own `[close]` policy. Tables merge key by key, so a drop-in that sets one
key of `[remote.hosts.server]` keeps the address `cm.toml` gave it; any other value replaces, arrays
included, so a drop-in can take an entry out of a list. A directory of its own rather than every `*.toml`
beside `cm.toml`, so other files can live there. `--config` and `$CM_CONFIG` name one file and read no
`conf.d`, which is what keeps a sandbox's `CM_CONFIG=/nonexistent.toml` from reading `/conf.d`. `cm config`
lists every file read, and an unknown key in a drop-in is reported with the file it is in.

The `~/.config` fallback exists because `XDG_CONFIG_HOME` usually comes from a shell's rc file, and a
process a GUI app starts directly never sees it. kitty launched from the Dock runs `cm attach` that way, and
its clients read no file at all while `cm config` in a shell reported the right one: the client's keys,
`log_level` and `[scrollback] pager` all silently took their defaults. `cm doctor` reports a server or an attached client
reading a different file from the shell it runs in, as `config-mismatch`.

An unknown key is ignored with a warning, and `cm config` lists it and exits non-zero. The split is
deliberate. Refusing everywhere is what a misspelled setting deserves, but the server reads the same
file, and `cm upgrade` stops the running server before starting the replacement: one key the new build
did not know left no server at all, with every session's shell alive and every attached client waiting
on a server that could never start. One file serves every build on a machine, so a key one build knows
and another does not is ordinary. Anything holding a shell up therefore carries on, and the one command
a person runs to ask why a setting does nothing is the one that fails.

## Example

Every setting without a table of its own comes first. In TOML a bare key belongs to whatever table
header precedes it, so a top-level setting written below `[overlay]` is read as `overlay.log_level`:
an unknown key, warned about and otherwise ignored, leaving the real setting at its default.

```toml
# Which of several attached clients sets the session's size:
# "leader" (default), "last-attach", "first-attach", or "smallest".
#
# Under "leader" the window you are typing in owns the size. That survives a reconnect: a client whose
# stream dropped, which includes a repaint and a server restart, keeps its place rather than handing the
# size to whichever window reconnects first.
resize_policy = "leader"

# Diagnostic log level: debug, info, warn, error, or off.
log_level = "info"

# How long an exited shim's diagnostic log is kept. "0" keeps every one.
shim_log_retention = "168h"

# How long a pre-migration snapshot of the database is kept, for rolling back.
database_backup_retention = "168h"

# Whether `cm rebind` ends the session it moves a name off.
rebind_replaces = false

# Where sockets and state live. Absolute paths: "~" is not expanded.
runtime_dir = "/tmp/cm"
state_dir = "/home/user/.local/state/cm"

# Keys, by where they are live. A session key is intercepted before the program
# sees it, so each one is taken from every program in the session; an overlay or
# picker key costs nothing, because cm is on screen when it is matched.
#
# A list replaces that action's defaults rather than adding to them, and an
# empty list unbinds it. `cm keys` prints what is in effect.
[keys.session]
detach = ["ctrl-\\"]        # detach_key is the older spelling and still works
prefix = ["ctrl-]"]         # prefix_key likewise
kill = ["f5"]               # any overlay verb, reached without the prefix

[keys.overlay]
next = ["n", "ctrl-f"]      # ctrl-n is the chooser's "down": `cm keys` reports a collision
last = ["l"]

[keys.tui]
kill = ["x", "delete"]

[scrollback]
# Retained per session, in lines. 0 means unlimited.
lines = 10000
# What ctrl-] [ shows it in, fed it on stdin. $CM_PAGER overrides this.
pager = "nvim -c 'Man!' -"

# How the overlay is drawn. See the prefix_key section for the grammar.
[overlay]
bar = "reverse"
body = "bright-white on color236"
selected = "bright-white on color241"

[env]
# Added to the built-in capture list. A trailing "*" matches by prefix.
capture = ["MY_TERMINAL_VAR", "PROJECT_*"]

# Removed from the effective list, including built-ins.
exclude = ["SSH_AUTH_SOCK"]

# Replaces the built-in list entirely, ignoring `capture`.
# capture_only = ["TERM", "KITTY_*"]

[persist]
# Persist the sessions named below. Off by default. An explicit --persist works either way.
enabled = true

# Name patterns that persist automatically. A trailing "*" matches by prefix.
sessions = ["kitty.*", "work"]

# What happens when a dead session is attached to: "shell", "none", or "command".
on_restore = "shell"

# Program names that may be re-run on restore without a per-session request.
safe_commands = ["nvim", "less", "htop"]

# Retained output per session. 0 means the default.
max_lines = 10000
max_bytes = 16777216

# Remove a dead persisted session after this long.
expire_after = "168h"

# Remove an ended session that saved no output after this long.
forget_unpersisted_after = "5m"

[close]
# What `cm close`, a terminal's window-close hook, does to an idle shell: "shelve" or "kill".
idle = "shelve"
# And to a session running something: "detach" or "kill".
busy = "detach"

[server]
# Start the server through launchd on macOS, so a Force Quit of the terminal app cannot end sessions.
# Makes cm the app macOS asks for privacy access; see below before turning it on.
launchd = false

[debug]
# Serve runtime profiles for `cm debug pprof`.
pprof = false
# Keep the last few seconds of execution trace for `cm debug flight`.
flight_recorder = false
flight_recorder_window = "10s"
```

## Top-level options

| Key | Values | Default |
| --- | --- | --- |
| `scrollback_lines` | the older spelling of [`scrollback.lines`](#scrollback) | |
| `resize_policy` | `leader`, `last-attach`, `first-attach`, `smallest` | `leader` |
| `detach_key` | `ctrl-<key>`, or `none` to disable | `ctrl-\` |
| `prefix_key` | `ctrl-<key>`, or `none` to disable the overlay | `ctrl-]` |
| `scrollback.lines` | integer; `0` is unlimited | `2000` |
| `scrollback.pager` | a shell command, fed the scrollback on stdin | `$PAGER`, then `less -R +G` |
| `grep.command` | a shell command `cm grep` appends `-e PATTERN --` and files to | `rg -n`, then `grep -n` |
| `overlay.bar` | a style: see [overlay](#overlay) | `reverse` |
| `overlay.body` | a style | `bright-white on color236` |
| `overlay.selected` | a style | `bright-white on color241` |
| `log_level` | `debug`, `info`, `warn`, `error`, `off` | `info` |
| `shim_log_retention` | Go duration; `0` keeps every log | `168h` (a week) |
| `database_backup_retention` | Go duration; `0` keeps every snapshot | `168h` (a week) |
| `rebind_replaces` | bool; `cm rebind` ends the session it moves a name off | `false` |
| `runtime_dir` | path | see [Directories](#directories) |
| `state_dir` | path | see [Directories](#directories) |

### scrollback_lines

The older spelling of `lines` in [`[scrollback]`](#scrollback), still read. When a file has both, the
table wins, as `[keys.session]` wins over `detach_key`.

### resize_policy

A session can have several clients attached, at different sizes, and only one size reaches the pty.
This picks which client's size wins. For a single client every policy behaves identically.

- **`leader`** gives sizing to the client that last typed. Only real typing transfers it: mouse
  motion, focus changes, key releases, and replies to queries never claim sizing.
- **`last-attach`** gives it to the newest client, so opening a second window on a session reflows
  the first.
- **`first-attach`** keeps it with the earliest client until it leaves, then passes it to the next
  earliest.
- **`smallest`** fits every client, minimizing each dimension independently, so nothing is cut off
  for anyone.

A read-only follower never owns sizing under any policy.

A client that upgrades in place, or reconnects after the server went away, is a window returning rather
than arriving, and that distinction is load-bearing in two directions.

Its size is recorded, which it has to be. A resume used to skip sizing entirely, on the reasoning that
the pty already matched the terminal coming back, and that left the client recorded as 0x0. Every policy
reads zero as "has not reported a size", so under `smallest` a window silently dropped out of the
calculation on upgrade and the session grew to another window's size.

But a resume acquires no sizing the window did not already hold. Under `leader` and `last-attach` a
returning window does not become the one that sizes the session, because the session may deliberately be
holding a size its departed leader set: leadership is unclaimed rather than transferred when a leader
detaches, so that a window nobody touched is not reflowed, and an upgrade is not a touch. Typing still
takes leadership as usual. Under `smallest` the size is a function of every attached client, so a
returning window's constraint applies immediately, and under `first-attach` sizing follows attach order,
which returning does not change.

When a resume does resize, it uses a plain resize rather than the forced SIGWINCH a fresh attach sends,
so an upgrade at an unchanged size costs the shell no redraw.

### detach_key

Accepts `ctrl-<key>` for a letter or one of the characters that have a control code (`[`, `\`, `]`,
`^`, `_`, `?`, `@`, and space), and `none` to disable detaching by key. `c-` is accepted as a
synonym for the `ctrl-` prefix, and the key is case-insensitive.

The key is detected in three encodings: the raw control byte, the kitty keyboard protocol form, and
xterm's modifyOtherKeys form, so it still works under a program that enables either protocol.

Nested cm sessions need no special setting: the key leaves the innermost session, and a second press
leaves the outer one. See "Who owns the detach key when sessions are nested" in
[architecture.md](architecture.md).

`cm attach --detach-key` overrides the setting for a single attachment. Use it when something
outside cm already claims the key, such as attaching from inside another multiplexer.
`cm detach [session]` is the same operation without a key, for a script or for detaching a session
other than the one you are in.

### prefix_key

The key that opens the overlay: a few rows at the bottom of the screen from which any cm command can
run without leaving the program in the session. Accepts the same spellings as `detach_key`, including
`ctrl-space`, and `none` to disable the overlay entirely. `cm attach --prefix-key` overrides it for one
attachment.

Detaching is unaffected and still takes one press of a detach key. Every one of these keys is live at
once, so `cm attach` refuses a configuration where a key is in both lists rather than choosing between
them: whichever lost would be silently unreachable.

Inside the overlay: `s` to switch and `k` to kill, both choosing from a filterable list rather than asking
you to type a name (`ctrl-j`/`ctrl-k` or the arrows move, enter chooses); `b` to name this session; `d` to detach; `t` for the full `cm tui` picker; `[` for the scrollback in a pager; `:` for any cm command; `?` for the rest.
Escape steps back one level and closes the overlay from the top; ctrl-c leaves from anywhere. Pressing the prefix or the detach key a second time forwards it to the program,
which is the only way to reach a key cm intercepts: `ctrl-\` never reached a pty from a cm client
before this, so SIGQUIT was unreachable inside a session.

`ctrl-]` was chosen for ergonomics and cost. Left ctrl with a right-hand key, unlike screen's `ctrl-a`
and tmux's `ctrl-b`, and the cheapest right-hand control code to take: `ctrl-o` is vim's jumplist-back,
`ctrl-u`, `ctrl-p`, `ctrl-n` and `ctrl-l` are readline's, and `ctrl-]` costs only vim's ctags tag-jump,
which an LSP's `gd` has largely replaced. `ctrl-space` has better ergonomics still and is spellable, but
is not the default because not every terminal sends NUL for it. See [overlay.md](overlay.md).

## [scrollback]

### lines

How much scrollback a session retains. libghostty prunes whole pages, so the effective limit is within
a page of the number given, in either direction: `2000` kept 1857 rows at 200 columns, where a page is
about 200 rows.

Memory is per row and per column, not per character of output: about 8 bytes a cell, whatever the line
holds. 100000 lines at 200 columns measured 235 MB resident, against 17.6 MB of text. cm compresses a
session's scrollback once its output has been quiet for 5 seconds, which took the same 100000 lines to 32
MB. Reading the scrollback back, as a restore on attach, `cm history`, or the pager does, decompresses it
until the next quiet spell.

### pager

The command `ctrl-] [` shows the session's scrollback in, as kitty's `scrollback_pager`. It runs through
`sh -c`, so it can carry arguments and quoting, and reads the scrollback, with its colors, on stdin. A
pager that reads keys from the terminal works: `less`, `nvim -`.

Resolved as `$CM_PAGER`, then this, then `$PAGER`, then `less -R +G`. cm's own two come before `PAGER`
so cm can have a pager without changing git's and man's. `cm config` prints the command that would run
and which of the four it came from. See [overlay.md](overlay.md).

## [grep]

### command

What `cm grep` searches with. It runs through `sh -c` from inside the directory holding one file per session,
with `-e PATTERN --` and the files appended, so it can carry flags: `rg -S`, `grep -niE`, `ugrep -i`. Any
tool that takes a pattern after `-e` and files after `--` works. `--grep-command` and `CM_GREP_COMMAND` override
it; unset, it is `rg -n` if rg is installed, then `grep -n`.

## [keys]

Every action bound by name, in one table per **place the key is live**. That is the only thing that
separates them, and it decides what a key costs:

- `[keys.session]` is matched in the byte stream before the program sees it, so each key here is taken from
  every program in every session, permanently. Two are bound by default, `detach` and `prefix`, and that
  number is small on purpose.
- `[keys.overlay]` is matched while the bar is up, so a key costs nothing and is free to be a bare letter.
- `[keys.tui]` is the same, in a program of cm's own.

`detach` and `prefix` are session actions like any other rather than settings of their own kind:
`detach_key`, `prefix_key`, `--detach-key` and `--prefix-key` all still work and mean the single-key case.

Any overlay verb can also be a session key, which is how `kill` or `name` is reached without the prefix
first. An interactive one lands you inside the overlay at that step -- a session key for `kill` opens the
chooser, one for `name` opens the prompt -- so it is one press instead of two, not a kill without a
question. The chooser's own keys (`up`, `down`, `choose`, `erase`, `clear-filter`) are not session actions,
since they act on a list nothing has opened; binding one there is reported.

A session key has to be a control combination or a named key. A bare character is refused, in the file and
on the command line: `detach_key = "a"` would make the letter unreachable in every program in the session,
and a typo is a likelier explanation than the request.

`cm keys` prints all three tables, which is also the list of action names, and exits non-zero on anything
unusable.

```toml
[keys.session]
detach = ["ctrl-\\", "f12"]
prefix = ["ctrl-]"]
kill = ["f5"]

[keys.overlay]
next = ["n", "ctrl-n"]
down = ["ctrl-j", "ctrl-n", "down"]
command = []

[keys.tui]
kill = ["x", "delete"]
```

Five rules, each with a reason:

- **A list replaces that action's defaults**, rather than adding to them. Adding is the friendlier default
  right up to the moment somebody wants a default gone, at which point it is impossible. An empty list
  unbinds, which is how a key is removed without giving it to something else.
- **A string is accepted where a list is**, since `detach_key = "ctrl-\"` has always been one and the new
  spelling of an old setting should not look different for no reason.
- **Per interface, not shared.** The same verb has different keys in each: the overlay kills with `k`
  under a program that is still drawing, the picker with `x` in a list where `x` is free. One shared table
  would have had to pick a winner and silently change one of them.
- **Keys are spelled as `cm send --key` spells them**: a name from the table (`enter`, `tab`, `up`, `f5`),
  `ctrl-<key>`, or a single character, with case kept so `g` and `G` differ. `alt-` is rejected, and the
  reason is the overlay: a terminal sends it as escape then the key, which cannot be told from the escape
  key at a read boundary.
- **Nothing here is fatal.** An unknown action name, a key that does not parse, and a key bound to two
  actions are all reported by `cm keys` and `cm config`, which exit non-zero, while cm itself carries on
  with the bindings it understood. One config file serves every build on a machine, and a typo that
  refused to attach would take a terminal away over a key nobody pressed. See "unknown settings" above.

Two keys cannot be moved. `ctrl-c` leaves the overlay and quits the picker, and `escape` steps back a
level and clears the picker's filter: a config that moved both elsewhere would leave a full-screen program
with no documented way out. One key cannot be bound in the overlay at all: `f3` arrives as `CSI R`, which
is also a cursor position report, and answering a program that is blocked on one beats binding a key.

A collision inside one interface is resolved by the order `cm keys` prints, earlier winning, and compared
by the bytes a terminal sends rather than by name. That matters for the pairs that look distinct and are
not: `tab` is `ctrl-i`, `enter` is `ctrl-m`, `escape` is `ctrl-[`, `backspace` is `ctrl-?`.

### overlay

How the overlay's three regions are drawn: the bar, the rows under it, and a list's selected row.

```toml
[overlay]
bar = "reverse"
body = "bright-white on color236"
selected = "bright-white on color241"
```

A style is a few words. A colour name sets the foreground, `on <colour>` sets the background, and
`bold`, `italic`, `underline`, `reverse` and `plain` set attributes:

```
reverse
bold black on white
white on bright-black
color15 on color238
#ffffff on #303030
```

Colours are the eight ANSI names (`black`, `red`, `green`, `yellow`, `blue`, `magenta`, `cyan`, `white`),
any of them with a `bright-` prefix, `default` for the terminal's own, `colorN` for 0 to 255, or `#rrggbb`.

There is deliberately no `faint`, and that is the reason this is configurable at all. The first version
drew the bar in reverse video and the rows under it in reverse *plus faint*, expecting a dimmer version of
the same swap. Faint dims the foreground, which reverse then draws as the background, so the rows came out
grey text on a grey field: fine in the terminal it was written in, near-invisible in the next one. The
defaults now name a colour *pair*, where the contrast belongs to the pair rather than to the theme, and
`color236` and `color241` are fixed entries in the greyscale ramp rather than palette entries a colour
scheme reinterprets. Both stay above 5:1 against near-white.

The defaults are checked on a dark and a light terminal, which is the only way to judge this: a screenshot
on each, not inference.

### log_level

The minimum severity recorded in the diagnostic logs. `off` disables them.

Logs live under the state directory, are owner-only since they record session names, directories,
and command lines, and rotate at 4 MiB keeping one previous generation. Read them with `cm logs`:

```
cm logs server            # the server's log
cm logs client            # every client's, shared
cm logs shim work         # one session's shim log
cm logs server -f         # follow
cm logs server --all      # include the rotated previous file
```

This is the diagnostic log, not session output. `cm history` is what the shell printed.

### shim_log_retention

How long an exited shim's diagnostic log is kept. There is one shim log per session, so without
pruning a machine that opens a session per terminal window accumulates a file per window.

The server prunes at startup and hourly after that. A log is kept regardless of age while its
session has a record, is live in the registry, or has a shim socket on disk, so `cm logs shim NAME`
works for as long as the name is listed. Age comes from the log's newest entry, falling back to its
modification time.

`shim_log_retention = "0"` keeps every shim log.

### database_backup_retention

How long a snapshot of the database taken before a schema migration is kept.

Schema changes are not reversible, so the snapshot is the only way back to a build that predates one. It is
taken whenever the schema moves, which includes the server a client starts automatically, and deliberately
*not* deleted when the migration succeeds: that is when it becomes useful rather than when it stops being.
Nothing needs to guard a migration that failed, because each one runs in a single transaction with its
version bump, so an interrupted upgrade leaves the database untouched.

What bounds it is that a snapshot's usefulness decays into a hazard. Every session created after it was
taken is missing from it, and a session missing from the database is one whose shim nothing can find again,
so restoring an old snapshot strands however many shells accumulated since. A week in, reinstalling the
newer build is the only sane recovery.

The file sits beside the database as `cm.db.v<version>.bak` and costs tens of kilobytes: 28672 bytes for a
snapshot of a database with one session, against a real install's 61440-byte database. Swept at startup and
hourly, on the same pass as the shim logs.

`database_backup_retention = "0"` keeps every snapshot.

### rebind_replaces

Makes `cm rebind` end the session it moves a name off, as though `--replace` had been passed.
`--replace=false` overrides it for one call.

Off by default, because the session left behind is a live shell and cm asks before ending one. On is the
right setting when your windows are per-window sessions: the vacated one is then the shell the emulator
made for that window and nothing else refers to it.

Two things are refused even with the setting on, since neither is what it asked for. A session with another
name is not this window's alone, and one running a foreground command has work in it; `--force` overrides
both. The busy check is skipped when the rebind is typed inside the session being replaced, because there it
cannot mean anything: `cm rebind` is itself a foreground command, so the session always reads busy.

## Directories

cm uses two directories, for different lifetimes. `cm config` prints both, and which rule chose
each.

| | Holds | Resolution |
| --- | --- | --- |
| runtime | sockets, and nothing else | `--runtime-dir`, `$CM_RUNTIME_DIR`, `runtime_dir`, `$XDG_RUNTIME_DIR/cm`, then `$TMPDIR/cm-$UID` |
| state | the database and logs | `--state-dir`, `$CM_STATE_DIR`, `state_dir`, `$XDG_STATE_HOME/cm`, then `~/.local/state/cm` |

The runtime directory holds `server.sock` and one `shim-NAME.sock` per session, and nothing else, so
it can live somewhere the system sweeps. A unix socket path cannot exceed 103 bytes; `cm doctor`
warns through `long-socket-path` before that becomes a failure. Set `$CM_RUNTIME_DIR` or
`runtime_dir` to something shorter if you need the room.

Inside the state directory, diagnostic logs are split by which process wrote them:

```
logs/server/server.log     the server's, of which there is one
logs/client/client.log     every client's, shared, with pid and boot fields
logs/shim/<session>.log    one per session's shim
logs/<session>.log         session output, which is not a diagnostic log
```

Clients share one file rather than having one each, since a client is short-lived and there can be
one per attached window. The `pid` and `boot` fields identify the writer.

## [env]

Controls which environment variables follow a client into a session.

| Key | Effect |
| --- | --- |
| `capture` | Adds patterns to the built-in list. A trailing `*` matches by prefix. |
| `exclude` | Removes patterns from the effective list, including built-ins. |
| `capture_only` | Replaces the built-in list entirely, ignoring `capture`. |

These configure the list captured on **every attach** and served by `cm get-env` to a shell that is
already running. They do not affect what a new session's shell is born with: that is the environment
of the client that created it, less the dynamic linker variables (`LD_PRELOAD`, `LD_AUDIT`,
`LD_LIBRARY_PATH`, and the `DYLD_*` family), and it is not configurable. A name the client does not have
comes from the server, which keeps only `HOME`, `USER`, `LOGNAME`, `SHELL`, `PATH`, `TMPDIR`, `TZ`, the
locale, the XDG directories and cm's own variables from whatever started it.

Two consequences worth stating. A client's secrets reach the sessions it creates, exactly as they
reach a terminal split started from the same shell; nothing is filtered by name. But nothing
forwarded is written to disk, whereas the captured list is recorded in the session record, which is
a file. That is why the captured list is an allow-list.

`SHELL` is forwarded like anything else, so a session runs the shell its creating client named.

### What is captured by default

Variables a terminal or session manager sets to describe itself, all of which go stale when that
terminal is replaced: `TERM`, `COLORTERM`, `TERMINFO`, `TERM_PROGRAM`, `TERM_PROGRAM_VERSION`,
`WINDOWID`, the `KITTY_*`, `GHOSTTY_*`, `ITERM_*`, `WEZTERM_*`, `ALACRITTY_*` and `FOOT_*` families,
`VTE_VERSION`, `DISPLAY`, `WAYLAND_DISPLAY`, and the `SSH_*` connection and agent variables. See
`internal/sessionenv` for the exact list.

`CM_CLIENT_HOST` is in the same list and is the one entry cm sets rather than reads. It names the machine
whose client created or last attached the session, and only when that machine is not this one, so a prompt in
a `--remote` session can show the host. Being captured is what retires it: attaching the same session where
it lives records no client host, so the diff removes it. See `docs/rpc.md`.

A session's shell captures these once, when it starts, and nothing outside a process can change its
environment afterwards. Reattaching from a different terminal, or from the same terminal after it
restarted, leaves the shell describing a terminal that no longer exists. kitty's `KITTY_LISTEN_ON`
is the sharp case, since every `kitten @` call goes through that socket; `SSH_AUTH_SOCK` has the
same shape, and a long-lived session quietly loses the ability to push to git.

`cm get-env` prints what the most recent client had, for a shell hook to apply.

A client on another machine records none of the variables naming something on its own machine,
`sessionenv.LocalOnlyVars`, so the diff unsets them rather than pointing a shell at a socket that is not
there. Its `SSH_AUTH_SOCK` is recorded as the session's agent link, which leads to the forwarded agent of
whichever client last typed. See "The ssh agent follows whoever is typing" in `docs/rpc.md`. Each
`[[remote.forward]]` socket it forwards is recorded the same way, as the session's link for that variable.

### Shell integration

```sh
# zsh: refresh before each prompt
precmd() { eval "$(cm get-env --format=posix)" }
```

```bash
# bash
PROMPT_COMMAND='eval "$(cm get-env --format=posix)"'
```

```fish
function cm_env --on-event fish_prompt
    cm get-env --format=fish | source
end
```

With no session argument, `get-env` uses `$CM_SESSION`, so a hook needs no configuration.

By default it prints only variables that differ from the current environment, so a prompt hook is
cheap. `--all` prints everything recorded. Output is plain `name=value` lines with a leading `-`
marking a variable the client no longer has; `--format=posix` or `--format=fish` selects
shell-eval output instead. There is no auto-detection, because `$SHELL` is the login shell rather
than the one running in the session.

A variable that vanished is reported explicitly rather than left at its stale value, and only for
variables cm manages, so a hook can never delete unrelated parts of the environment.

## [persist]

Whether a session's content survives a reboot. Only content can survive: the pty and the shell are
gone unconditionally. See [persistence.md](persistence.md) for how restore works.

| Key | Values | Default |
| --- | --- | --- |
| `enabled` | boolean | `false` |
| `sessions` | name patterns; a trailing `*` matches by prefix | none |
| `on_restore` | `shell`, `none`, `prefill`, `command` | `shell` |
| `safe_commands` | program names | none |
| `max_lines` | integer; `0` means the default | `10000` |
| `max_bytes` | integer; `0` means the default | `16777216` (16 MiB) |
| `expire_after` | Go duration, must be positive | `168h` (a week) |
| `forget_unpersisted_after` | Go duration, must be positive | `5m` |

- **`enabled`** turns on the name patterns in `sessions`, and nothing else. A session started with an
  explicit `--persist` persists whatever `enabled` says, so the setting is needed only to persist
  sessions by name.
- **`on_restore`** decides what happens when a dead session is attached to. `shell` starts a fresh
  shell in the recorded directory, `none` leaves the restored content as history and starts nothing,
  `prefill` types a command declared with `cm restore-with` onto the new shell's prompt without running
  it, and `command` runs the declared command, or re-runs the recorded one verbatim when nothing was
  declared. A declared command runs only when `safe_commands` matches it or the session asked with
  `--on-restore=command`; otherwise it is prefilled. See [restore-command.md](restore-command.md).
- **`safe_commands`** lists program names that may be re-run on restore without a per-session
  request. It is a convenience, not a safety boundary: it matches the program name only, so listing
  `nvim` also matches an nvim invocation that writes files.
- **`max_bytes`** applies regardless of `max_lines`, so one very long line cannot fill the disk.
- **`expire_after`** and **`forget_unpersisted_after`** bound how long records are kept. Both reject
  zero, which would delete a session's record the moment it ended.

## [close]

What `cm close` does to the session a closed window showed, once no other window shows it. See
[cli.md](cli.md#closing-a-window) for the whole policy.

| Setting | Values | Default |
| --- | --- | --- |
| `idle` | `shelve`, `kill` | `shelve` |
| `busy` | `detach`, `kill` | `detach` |

- **`idle`** is a shell at its prompt. `shelve` keeps it to restore, for `expire_after`; `kill` ends it. One
  that saves no output is killed either way, having nothing to shelve to.
- **`busy`** is a session running a command, inside a command frame, whose program reports work, or whose
  shell never reported a prompt, so nothing says it is idle. `detach` leaves it running, to be found again
  in its space; `kill` ends it.

`kill` for both is for someone who closes a window only to be done with it, and keeps a session with the
detach key instead. Read by the server that owns the session, so each host keeps its own: a server can keep
`busy = "detach"`, so a long job there outlives a laptop window closing on it, while the laptop kills its
own. A session another window still shows is never ended, whatever these say.

## [server]

How a client starts a server. Read by the client that starts one, from the file the server will read, so a
change applies from the next `cm server restart`.

| Setting | Values | Default |
| --- | --- | --- |
| `launchd` | `true`, `false` | `false` |

- **`launchd`** starts the server through a one-shot launchd job on macOS, and is ignored elsewhere. Each
  choice gives up something:
  - **Off**, the server and every session stay in the coalition of the app that started the first client, as
    tmux's do. Force Quit on that app's "Running in Background" Dock icon ends all of them, which is how 27
    sessions died at once. macOS privacy checks (TCC) ask that app, which is usually a terminal the user has
    approved already.
  - **On**, the server gets a coalition no app owns. But cm becomes the TCC responsible process for every
    program in a session, so access to Downloads, or to another app's data, is asked of cm. `op vaults list`
    reported not being signed in because it could not read 1Password's group container. An ad-hoc signed cm
    loses any grant at the next install, so on is livable only with a signed build: `CM_CODESIGN_IDENTITY`
    makes `mise run install` sign with that keychain identity, creating a self-signed one under that name the
    first time.

  See [architecture.md](architecture.md#where-a-server-is-started-from-on-macos).

## [remote]

How cm reaches a server on another machine, for `--remote ssh://host`. See
[rpc.md](rpc.md) for the transport itself and its measurements.

| Setting | Values | Default |
| --- | --- | --- |
| `ssh_command` | a command line, split on spaces | `ssh` |
| `connection_persist` | Go duration; `0` shares nothing | `1m` |
| `local_name` | this machine's name in a qualified reference | the short hostname, lowercased |

- **`ssh_command`** replaces ssh. A command line rather than a program, because the useful
  overrides are several words: `kitten ssh`, which reuses connections of its own, or an
  `ssh -F` naming another config. Overridden by `--ssh-command` and `$CM_SSH_COMMAND`, as
  flags and the environment override every setting here.

  Whatever it is still receives cm's own ssh options, so it has to accept them and has to
  pass bytes through unaltered. A wrapper that allocates a pty corrupts the protocol rather
  than failing, because a terminal line discipline rewrites the newlines in it. That is
  survivable rather than mysterious: the proxy opens with a banner, so the first connection
  reports `expected a cm proxy, got ...` instead of a session that misbehaves later.

  There is no shell quoting, so a path containing a space cannot be written here.

- **`connection_persist`** is how long one shared ssh connection to a host outlives the
  command that opened it. Sharing takes a `cm ls --remote` from 170ms to 60-70ms, measured on
  loopback, and what it leaves behind is one ssh process per host holding a connection for
  this long after the last cm command.

  `0` turns sharing off, which is why this is a duration rather than a switch and a duration:
  a host where `ControlMaster` is unwelcome and a host where a minute is too short are the
  same setting at different values.

  cm keeps its own connection rather than joining one the user's `~/.ssh/config` sets up,
  because finding theirs means parsing their config or paying an `ssh -G` on every
  invocation. Setting this to `0` is how to use only theirs.

### [[remote.forward]]

```toml
[[remote.forward]]
env = "FNOX_FORWARD_SOCK"                      # the variable naming it on the far end
socket = "~/.cache/fnox/forward.sock"          # the socket on this machine
hosts = ["chancez-dev"]                        # optional: only these remotes
```

A unix socket on this machine that `cm attach` brings to sessions on another host with `ssh -R`, and
the variable a program there finds it through. The case it was built for is `fnox forward serve`, so
`fnox` in a remote session reads allowlisted secrets from the laptop's password manager. Like the ssh
agent, the variable leads to the socket of whichever client last typed.

- `env` is required, a variable name other than `SSH_AUTH_SOCK`, which ssh's `ForwardAgent` covers.
- `socket` is absolute or starts with `~/`. A socket that does not exist when a connection is made is
  not forwarded, so a session created then is born without the variable.
- `hosts` matches a `[remote.hosts]` name or an ssh host. Empty means every remote, which for a secrets
  socket is every host that can then read the secrets it serves.

Only an interactive attach forwards. A connection carrying a forward never shares a master, so each
attach and reconnect pays a full ssh connection. See "Other sockets follow the same way" in
[rpc.md](rpc.md).

### [remote.hosts.NAME]

```toml
# conf.d/local.toml, on the laptop only
[remote]
local_name = "laptop"

# cm.toml, shared
[remote.hosts.laptop]           # this machine on the laptop, a remote everywhere else
[remote.hosts.white]            # the ssh alias white, with [remote]'s settings

[remote.hosts.server]
address = "ssh://me@server.lan/home/me/.local/bin/cm"
ssh_command = "kitten ssh"
connection_persist = "10m"

[remote.hosts.dev]
address = "ssh://chancez-dev"
local_forwards = ["3000", "8080:3000", "5433:db.internal:5432"]
```

Names a remote, so `--remote server` means it and `server:@a7k2m9x4` names a session on it. Every key
is optional: `address` defaults to the name, read as an ssh alias, and `ssh_command` and
`connection_persist` default to `[remote]`'s. A configured name wins over an ssh alias of the same name.
Names are letters, digits, `-`, `_` and `.`.

A qualified reference spells the host by this name, so the names have to agree across machines. That is
why it is a name rather than a hostname, which does not reconstruct the ssh alias that reaches a host.
One hosts list can be shared by every machine, in `cm.toml`: the entry named after this machine's
`local_name` is this machine, skipped as a remote, and `--remote` or a qualifier naming it stays here, so
one command line works from every host. `local_name` is the one thing that differs, so it belongs in a
`conf.d` file, and needs none where the short hostname already is the name. `cm config` prints every host
as resolved and fails on one that is not usable, rather than the command that first names it failing.

`local_forwards` are ports on the host made reachable on this machine's localhost while a client to it is
attached from here, as `ssh -L` would: `"3000"` is port 3000 on the host itself, `"8080:3000"` is that
port at localhost:8080 here, and `"5433:db.internal:5432"` is `db.internal:5432` as the host resolves it,
at localhost:5433 here. They live on cm's shared connection
to the host, so they last while any window to it is open and for `connection_persist` after the last one
closes; `0` there leaves them nowhere to live, and none are set up. A port already in use here costs that
forward, logged to the client log, and never the attachment. Per host only, since a port binds once per
machine. `cm forward HOST PORT` adds one at runtime and `cm forward --cancel HOST PORT` removes it. See
"Ports go the other way" in [rpc.md](rpc.md).

`LocalForward` in `~/.ssh/config` also applies to cm's connections, but is clean only while attachments
share one connection. With the agent forwarded or a `[[remote.forward]]` configured, each attachment
takes a connection of its own, so a fixed `LocalForward` binds for the first window only and goes when it
closes. `local_forwards` does not have that problem.

Listing hosts is not a default remote either: nothing goes to one unless a command names it.

There is deliberately **no default remote**. A setting naming one would point every cm command
in every shell at another host, including the ones that answer about sessions, and the local
behavior of a command is not something a config file should change invisibly. `$CM_REMOTE`
points one shell or one window at a host, which is the scope that fits.

## [debug]

### pprof

Makes the server, every shim, and every attached client serve Go runtime profiles on a socket in the
runtime directory, `debug-<process>.sock`. `cm debug pprof` fetches one into a file for `go tool pprof`, or
`go tool trace` for `--profile trace`:

```sh
cm debug pprof work                         # the shim behind session "work", 10s of CPU
cm debug pprof --server --profile trace --seconds 5
cm debug pprof --client 4242 --profile goroutine
```

Read when each process starts, so it reaches a running server after `cm server restart` and a session
only once it is started again. Off by default; a process that is not asked to profile pays nothing.

Which process to profile depends on where the time goes: the shim owns the pty and the persisted log, the
server the terminal model, the client the writes to your terminal. Slow nvim scrolling with persistence on
was in the shim, which is why every process serves its own.

A line-based request over the socket rather than `net/http/pprof`, which would have added 3.5 MB to the
binary (28.2 to 31.7 MB) and about 1ms to every cm invocation for a setting that is off by default.

### flight_recorder

Makes the same processes keep the last `flight_recorder_window` (default `10s`) of their execution trace in
memory. `cm debug flight` writes it to a file for `go tool trace`, so a stall can be looked at after it has
happened rather than reproduced under a profiler:

```sh
cm debug flight work                        # what the shim behind "work" just did
cm debug pprof --server --flight            # a CPU profile, then the trace of the same 10s
```

Independent of `pprof`: each serves the socket on its own, and each refuses requests for the other when it is
off. Read when each process starts, as `pprof` is.

What it costs, measured on an M3 Max with the recorder in the server and a shim:

| | off | on |
|---|---|---|
| 3 runs of 50 MB of output, wall time per run | 4.30-4.71s | 4.50-4.51s |
| server CPU over those runs | 11.91-12.02s | 11.95-11.99s |
| idle server CPU per 60s | 80ms | 170ms |
| idle shim CPU per 60s | 0ms | 100ms |
| idle shim resident memory | 20.4 MB | 22.1 MB |

Nothing measurable under load, and about 1.5ms of CPU per second per idle process for the recorder's own
wakeups, so the cost grows with the number of sessions rather than with what they do. A 10s window measured
96 KB for an idle shim and 5.2 MB for a server under 11 MB/s of output; the buffer is capped at 1 MiB per
second of window, at least 4 MiB, and a heavier burst shortens the window rather than growing the buffer.
