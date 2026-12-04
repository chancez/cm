# CLI

Notes on using cm from a script or a shell startup file. For the config file, see
[config.md](config.md).

## Naming a session, and referring to one

Every command that takes a session takes a *reference*, which is either a name or an ID with an `@` in
front of it. `@` cannot appear in a name, so the two can never be confused, whatever a session is called.

```
cm attach work            # by name
cm attach @a7k2m9x4       # by identity
```

Which to use in a script is a real choice rather than a style question. A name is a binding and can be
pointed at a different session at any time, by `cm bind` or by `cm switch`, so anything that records a
session and comes back to it later should record the ID: `cm list --json` reports it as `id`, and a session
answers to it for as long as it exists. `CM_SESSION` inside a session is the ID for exactly this reason, so
`cm read $CM_SESSION` cannot end up reading somewhere else.

A session may also have no name at all, which is what `cm attach` with no argument and `cm run -d` produce.
`cm list` shows such a session by its ID reference in the NAME column, so whatever is printed can be pasted
straight back into another command.

A session may equally answer to several names, and the NAME column shows all of them, comma separated and
oldest first. That is what makes an alias worth binding: a per-window session the terminal emulator named
`kitty.325` can also be `refactor`, and both are in the listing, so finding it is reading a row rather than
grepping one.

```
$ cm bind refactor          # names the session this is run in
$ cm list
NAME                ID         PID    CLIENTS  STATE    CREATED  CWD
kitty.325,refactor  @yych7tdc  43668  1        running  4m       ~/projects/cm
$ cm attach refactor
```

Where a set of names is wider than the column, whole names are dropped and a `+2` says how many, rather
than one name being cut in half: everything the column shows is meant to be typeable. `cm info` and
`cm list --json` carry the full set in `names` either way.

`cm switch` moves this window's client to another session and leaves every name alone, so a restarted
terminal returns to the session it always named. `cm rebind` moves the window's name as well, which is what
makes it stick. `cm rebind --replace` also ends the session the name came off, and `rebind_replaces` makes that the
default. Both need the session to exist. `cm attach --rebind` and `cm attach --switch`, run inside a session,
create it first, as `--no-attach` does, then move the window as `cm rebind` or `cm switch` would, so `cm attach
--rebind white:work` from a shell in a local session makes `work` on white and the window shows it, rather than
nesting a second client inside the local session. They are refused outside a session, with `--no-attach` or
`--read-only`, and for a remote given as an address, which a window's name cannot point at. `cm bind` and `cm unbind` manage names: between them they cover giving a session a second name and moving a
name to another session. `cm rename` is the two in one, and drops the old name only when the session had
exactly one. `cm bind <name>` with no session names the session it is run
in, from `CM_SESSION`, the same way `cm tag`, `cm report` and `cm info` default. The same two are a key each where a
session is in front of you: `ctrl-] b` in an attached session, `b` in `cm tui`, both adding a name rather
than moving one. Renaming a session a terminal emulator named is the case to be careful with, and
[tui.md](tui.md) says why. `cm bind --borrow` marks a name whose kill releases the name
instead of killing the session, which is what a per-window name wants once its window is borrowing a
session that lives elsewhere. `cm kill --json` reports those as `unbound` rather than `killed`, and a
teardown script should treat them apart: the session named there is still running.

### A session on another host

```
cm attach server:@a7k2m9x4     # on the remote named server in [remote.hosts]
cm kill server:job
cm info laptop:work            # here, when this machine's remote.local_name is laptop
```

A reference qualified with a host is the same command run with `--remote` naming that host, so every
command that takes a session takes one. The client strips the host before sending anything, and no server
sees a qualified reference. Only a host this machine knows is read as one: a name in `[remote.hosts]`, or
this machine's own `local_name` (docs/config.md), which stays here. `nowhere:job` is refused as a host
nobody configured, and a colon elsewhere, such as in `cm tag url=http://x`, is left alone. Sessions on two
hosts in one command, or a qualifier that disagrees with `--remote`, are refused rather than one winning.

What a window should store is the qualified ID, `server:@a7k2m9x4`: an ID survives a rename, and the host
makes it mean the same session from every machine whose config names that host the same way. An upgrade's
re-exec keeps the host, as `--remote`.

`cm switch` and `cm rebind` are the exception: they move a window of this machine's, so they run here and
the target's host is where the window goes. `cm rebind white:work` looks `work` up on white, moves the
window's client there, which re-execs in place as `cm attach white:@id` since a client's connection
reaches one server, and makes the window's name a pointer to `white:work`. Every command given the name
then runs against white, read from this machine's database before routing, so a restore that attaches by
the name follows it; following costs nothing measurable, 34 to 35ms for `cm info` against 38.7ms without.
The pointer is what was typed, so a name there recreates its session once it has ended, and it is
borrowed: `cm close` or `cm kill` by it releases it and leaves white's session alone, which is what a
window-close watcher wants. `bind`, `unbind`, `rename` and `forget` also act on the name itself rather than
following it. The server refuses to move a window whose client predates this, which would otherwise try
the remote reference here and close; `cm clients upgrade` first. See docs/ideas.md, "A window is bound to
a name, and a name may point to another host".

`cm ls --all-hosts` (`-A`) lists this machine and every host in `[remote.hosts]` together, with a HOST
column first and `host` in the JSON, so each row's reference is `HOST:NAME`. The remotes are asked in
parallel, without starting a server on any, five seconds each. One that does not answer is shown from its
last listing, kept under the state directory in `remote-listings/`, with `(stale 5m)` in its HOST cell,
`stale_since` in the JSON, and a line on stderr; with no listing kept, only the stderr line. A remote that
did not answer is not asked again for 30 seconds, by any command, so a script listing every two seconds
pays the five-second bound once rather than every time: measured at 5.04s for the listing that found a
hung host and 47 to 50ms for the next. A session a
name here points at shows it, `job <- kitty.1234`, and `pointed_by` in the JSON. Opt in rather than the
default, since a script that lists often, as kspaces does, would otherwise pay an ssh round trip per call.

Completion offers each configured host as `server:` after the local sessions, and `server:<TAB>` asks that
host's server for its sessions, within the five seconds any remote completion gets. A host that does not
answer completes nothing rather than holding the prompt.

#### Ports on another host

```
cm forward dev 3000                    # dev's localhost:3000 at localhost:3000 here
cm forward dev 8080:3000               # dev's localhost:3000 at localhost:8080 here
cm forward dev 5433:db.internal:5432   # db.internal:5432 as dev resolves it
cm forward --cancel dev 8080           # whatever cm forwarded to localhost:8080
```

`ssh -L` on cm's shared connection to the host, for a port found while working. `PORT:HOSTPORT` is not
ssh's syntax, where two parts are a bind address and a port; cm takes no bind address, so the two-part
form means a different port on the host's own localhost. ports a host always needs
go in its `local_forwards` (docs/config.md). Run here, not in the remote session: the listener is on this
machine. A forward lasts while any client to the host is attached from here, and for
`connection_persist` after the last one detaches, so with nothing attached it lasts only that long. A port
already in use here fails the command, and the others given with it are still set up.

A bare port given to `--cancel` is the local port, and cancels whatever cm forwarded there, from the command
line or from `local_forwards`. ssh cancels a forward only when given it exactly as it was added, so cm keeps
the full spec of each forward it added in a file beside the control socket.

## Attaching with a command

`cm attach NAME -- CMD` runs CMD only when the attach creates the session, which includes starting afresh
under the name of an ended session that saved no output. An ended session that saved output comes back as
it was instead, on the one revive path below, so CMD is ignored with a notice on stderr. When the session is
already running there is nothing to run it in, and what happens is `--if-running`:

| `--if-running` | Session running, command given |
| --- | --- |
| `error` (default) | fails, naming the session, and leaves it untouched |
| `attach` | attaches, and does not run the command |

Without a command `--if-running` has no effect, since attaching drops nothing; that is what a terminal
emulator restoring a window by name does. `CM_IF_RUNNING` sets it, like every flag.

`error` is the default because `attach` was the only behavior and it failed silently: `cm attach work --
make` on a running work attached, exited 0, and never ran make, which reads as success to whoever passed
it. Measured with `--no-attach` and with an interactive attach alike.

The policy applies to an attach's first Open only. A reconnect after a server restart, a `cm clients
upgrade` replacement, and a switch all return to a session this client already has, and the first two
re-send the command, so `error` there would refuse the session the client itself created: a reconnect
would wait out the refusal as an outage, forever, and an upgrade would close the window. An Open from a
client predating the flag attaches as it always did.

It is an enum rather than a boolean because a third answer is foreseeable: replacing the running session
with one running the command, the same idea as `cm rebind --replace`.

### Running the command in the shell

By default CMD runs in place of the shell, so the session ends when CMD does. `--in-shell` starts the
shell as usual and runs CMD in it at its first prompt, so quitting CMD leaves that shell at a prompt.
This is kitty's `cmd_at_shell_startup`, and the same path a revive takes for a declared resume command
(see [restore-command.md](restore-command.md)): cm's shell integration runs CMD itself from
`CM_RESTORE_COMMAND`, and a shell without it has CMD typed in once it sends its OSC 133 prompt marker, or
after 10s for a shell that sends none, and nothing typed if a command has started in the shell by then.

It is for a window that should outlive its command, kitty's `launch --hold`. The usual way to get that,
`cm attach NAME -- sh -c '"$@"; exec "$SHELL" -l' sh gr`, starts the program before any shell exists,
so no preexec hook runs. cm never heard the command start: `cm list` showed it running nothing, `cm wait
--until idle` returned while it ran, and `cm doctor` reported the session as having no shell integration.
Typed, the shell runs it as if the user had, so its integration reports it and the title hook fires.

The session records the shell, not CMD, so a revive restores a shell. An older server ignores the flag
and runs CMD in place of the shell.

## Creating without attaching

`cm attach --no-attach` creates a session at a size, since no window is there to give it one:

| Caller | Size |
| --- | --- |
| `--size COLSxROWS` | that size |
| stdout, stderr, or stdin is a terminal | that terminal's size, the first of the three that is one |
| none of them | 24x80 |

A shell draws its first prompt at whatever size it starts with, and a window attaching later does not
undo that. Created at 80 columns and attached from a wider window, zsh's right prompt sat mid-line until
the next prompt. The caller's terminal is the best guess at the window that will attach; `--size` is for
a caller with no terminal that knows the window, such as an editor plugin about to open a split. stdout is
not enough on its own because `name=$(cm attach --no-attach)` captures it. `--size` without `--no-attach`
is refused, since an attaching client sizes the session from its own terminal.

The size applies only to a session the command creates or revives. A running session keeps its size:
until `Open.no_attach` existed, a `--no-attach` on a detached 40x150 session resized it to 24x80, since a
session with no leader handed sizing to the first client to open it.

## Ending a session, and forgetting one

Two operations, deliberately two commands, because they act on different things. `cm kill` stops a
shell. `cm forget` removes a record.

Killing also forgets: the record, the names and any saved output go with the shell. That is the default
because almost every kill comes from a terminal emulator's window-close watcher, and with one session
per window, a row left behind for every window ever closed is what the list fills up with. `cm kill
--keep` is the other case, ending a session in order to look at what it did: the shell stops, the
session is listed as exited, and `cm history` still works. `--keep` and `--force` are refused together,
since force also means "forget it even if the shim cannot be reached".

`cm forget` is for a session that has already ended, and refuses one that is still running. There is no
override, which is what the separation buys: kill cannot refuse on those grounds, because ending a
running shell is its whole job. `cm forget --ended` clears every ended record at once, spelled unlike
`kill --all` because it means something narrower and touches nothing that is running.

For a session whose shim cannot be reached at all, `cm kill --force` remains the escape hatch. Forget
declines that case on purpose: `ECONNREFUSED` from a shim means busy at least as often as it means gone,
so treating unreachable as dead would forget a live shell that was merely slow. A row recorded as
running is marked dead by the next server start, and can be forgotten after that.

Records also go on their own, on the schedule `expire_after` and `forget_unpersisted_after` set. See
[persistence.md](persistence.md). `cm kill --keep --expire-after DURATION` gives one kept session its own
retention instead, a Go duration or `never`; `cm kill NAME --keep --expire-after never` keeps a session
restorable indefinitely, which is how kspaces suspends one. `cm info` reports it as `expire_after`, empty
for a session on the schedule. `--expire-after` needs `--keep`, and is refused against a server that
reports capabilities without `kill.expire-after` rather than being silently ignored.

## Closing a window

```sh
cm close [SESSION] [--client-pid PID] [--json]
```

For a terminal emulator's window-close hook, in place of `cm kill`. The server decides, so the rule is
the same on every host and in every terminal:

| Session | `cm close` |
| --- | --- |
| another window still shows it | `kept`: only the closed window's client detaches |
| a command running, a command frame open, a program reporting work, or no OSC 133 ever seen | `detached` |
| idle at a prompt, saving output | `shelved`, kept for the configured `expire_after` |
| idle at a prompt, saving no output | `killed`, which loses only its scrollback |
| reached by a name that borrowed it | `unbound`: the name is released, as `cm kill` by it does |
| not running | `not_running` |

The `detached` and `shelved` rows are the defaults; `[close]` in the config can kill either kind instead. See
[config.md](config.md#close).

A command frame counts because OSC 133 alone does not: a remote shell's prompt markers arriving through a
local `ssh` read as the local shell idle, while the frame the local shell opened for the ssh stays open.
`--client-pid` names the closed window's client; without it every client detaches. Only ever run on a
stated close, since over `--remote` a dropped link and a closed window look the same to the server.
Refused against a server without the `close` capability.

## Shelving a session, and restoring it

```sh
cm shelve [NAME]... [--tag K[=V]]... [--expire-after DURATION|never] [--json]
cm restore NAME... [--tag K[=V]]... [--size COLSxROWS] [--on-restore MODE] [--json]
```

`cm shelve` ends a session's programs and keeps everything needed to bring it back as it was: the
record, names, tags, saved output and declared resume command. The session is listed with the state
`shelved`, beside `running`, `exited` and `dead`. With no name it shelves the session it runs in, from
`CM_SESSION`, as `cm detach` and `cm bind` default; `ctrl-] z` in the overlay is that. It is not SIGTSTP, which is what "suspend" means in a
shell: nothing is stopped to be continued. The shell is sent SIGHUP as `cm kill --keep` sends it, the
declaration is frozen as it was when the shelving began, and the server waits up to 3s for the shell and
anything else the hangup reached to exit, then SIGKILLs what is left. The wait is why a shelved session
is never recorded as `dead`: the shim stops serving shortly after it answers a Shutdown whether or not the
shell has exited, so zsh under `cm kill --keep` was recorded as dead with no status.

| Session | `cm shelve` |
| --- | --- |
| running, saving output | ended, then shelved |
| exited or dead, saved output | shelved as it stands, keeping its declaration |
| already shelved | reported as `NAME is already shelved`, nothing changes |
| saved no output | refused: a restore would come back to an empty screen |

A shelved session does not expire. `--expire-after` gives it a retention counted from the shelving,
the same per-session retention as `cm kill --keep --expire-after`, and `cm info` reports it as
`expire_after`, `never` by default. `cm kill` and `cm forget` remove one at once; `cm forget --ended` leaves
it, since that clears what was left behind and this was kept on purpose.

A client attached when its session is shelved stays up, wherever the shelve came from: `cm tui`, the CLI,
or a keeper such as kspaces'. It shows the session's last screen dimmed under a box saying it is shelved,
with a Restore and a Detach button: `r` or a click on Restore opens the session again, which revives it
as `cm attach NAME` would, under the same `on_restore` rules as `cm restore`; `d`, `q`, ctrl-c, the detach
key or a click on Detach leaves as a detach does. Every client on the notice also goes back to the session
once it runs again, however it was restored. The server tells the clients only once the shelve has
finished, so a Restore pressed at once finds the session shelved and its processes gone. A client with no
terminal of its own, such as `cm read --follow`, ends as it does for an exit, and so does an older client.
See [overlay.md](overlay.md#a-shelved-session-keeps-its-windows).

`cm restore` starts an ended session that saved output again without attaching, which is the same revive an
attach performs, and there is one: an exited session, one dead after a reboot or a crash, and a shelved
one all come back the same way. A shell starts in the recorded directory, the saved output is replayed,
and the declared resume command, else the typed command, else a spawn argv that is a program, is
handled by `on_restore` with its usual permissions: the restore's or attach's `--on-restore`, else the one the
session was created with, which its record keeps as `on_restore`, else the config's. The retention is cleared. A running session is reported as `NAME is already running`, and one
that saved no output is refused. `cm attach` on an ended session brings it back and attaches, and
`--no-attach` is a restore. Either way a command after `--` is ignored and the client's own directory is not
used, but `--dir` is: `Open.cwd_explicit` says it was asked for, because every client fills the directory
in. The states differ only in how the session got there, its label, its retention, and `cm forget --ended`
leaving a shelved one alone.

The revive path used to run an attach's command for an exited or dead session, in the client's directory,
and that is what kept a reboot from bringing a session back the way shelving did: a terminal restoring a
window that it had opened with `cm attach NAME -- ARGV` replays that argv, so the window reran its original
program and the resume command it had declared was never used.

`cm run` keeps its own command rather than reviving this way. `cm run --session NAME -- CMD` on an exited or
dead NAME reuses it in place,
same ID and names, its saved output replayed ahead of CMD's, with CMD as the session's command; the run
prints both and exits with CMD's status. A run must never drop its command, so on a shelved session,
which would come back as its declared program, it is refused instead, with `NAME is shelved; cm restore NAME
or cm attach NAME brings it back, cm forget NAME discards it`, and nothing changes. The server tells a run
by `capture_output`, which only `cm run` sets, so the rule holds for any client, and `cm run` asks first
only so the message is not wrapped in the transport's error text.

Both commands are refused against a server that reports capabilities without `shelve`, naming the
restart that fixes it. `cm attach` needs no check: a server that predates this reports no session as
restorable, and the client prints the notice only for one it does.

## Spaces

```sh
cm attach --space NAME ...        cm run --space NAME ...
cm list --space NAME
cm space list [--json]
cm space create NAME
cm space remove NAME [--force]
cm space move SPACE [SESSION]... [--json]
```

Every session is in exactly one space. A created session goes in the one `--space` names, else in the
space of the session the command runs in, from `CM_SESSION`, else in `default`. A revive keeps the space
its record was in and an attach to a running session ignores the flag, as both ignore `--tag` for a key
the session already has: a terminal restoring a window passes a guess. `cm space move` is how a session
moves, ended ones included, and it creates the space it names. A new
session from the overlay goes in the space of the session the window is on.

A space is a record of its own, so it outlives its sessions: `cm space list` shows each with its session
and running counts, empty ones included. `cm space remove` refuses a space that holds any session,
shelved and exited ones included, and `default`. `--force` ends every session in it first, by ID as
`cm kill` and `cm forget` would, so a name borrowed into the space does not turn the kill into a release:
running sessions are killed and ended ones forgotten, their saved output with them, and each is printed.
One whose shim does not answer is left recorded, as `cm kill` without `--force` leaves it, and the space
stays with it, the command naming the session. `default` is refused before anything in it is ended. A
server predating `--force` ignores it and refuses a space with sessions. Names are a session name's characters, so `:` is refused, which a
qualified reference to another host will need. Unlike a session name, one may start with `.`, since kspaces
names a space after its repository's directory and `~/.dotfiles` is `.dotfiles`; `.` and `..` are refused.

The session is told nothing. cm exports no `CM_SPACE`, which every flag's `CM_` binding would read as
`--space` and which would go stale on a move; the server resolves the calling session through
`Open.space_from` instead, which is cleared under `--remote` since it names a local session. In its place
the client asks this machine's server for the calling session's space and sends it as the new session's, so
`cm attach white:foo` from a session in `homelab` creates `foo` in `homelab` on white. `CM_SPACE` set by
hand is read as `--space` and not inherited by a session's shell.

`cm list` shows a SPACE column once some session is outside `default`, and `space` in its JSON and in
`cm info`. Every `cm space` command and `cm list --space` are refused against a server without the `spaces`
capability, which would ignore the filter. `cm attach --space` is not checked, since the attach handshake
reports no capabilities and attach is every window's startup; an older server files the session in no
space.

### Space metadata

```sh
cm space meta list SPACE [--prefix P] [--json]
cm space meta get SPACE KEY [--json]
cm space meta set SPACE KEY [VALUE | --file PATH|-] [--if-revision N] [--json]
cm space meta remove SPACE KEY [--if-revision N]
```

Values a space holds for other tools, which cm stores and never reads: a terminal's layout of a space's
windows, so another machine viewing the space can lay them out again. On the sessions' host because that
is the one place every viewer reaches, and over `--remote` like everything else. See docs/ideas.md,
"Layouts follow the sessions".

Keys are a space name's characters plus `/`, up to 128 bytes, namespaced by convention
(`kspaces/layout/main`). Values are up to 64 KiB, about 17 times the largest of the 23 kitty session files
kspaces had written on a machine in daily use. `get` prints the value as stored; `--json` base64-encodes
it beside its revision. `set` creates the space, as `move` does, and `remove` of a key already gone
succeeds. Removing a space removes its metadata, so a space made again under the same name does not
inherit a layout of windows that belonged to the old one.

Every write gives the key a new revision, never reused even across a remove, so a writer holding one can
tell whether anything was written since it read. `--if-revision N` writes only at revision N, 0 meaning
absent. Exit status 2 means the key was not as asked: absent for `get`, elsewhere for `--if-revision`. A
caller saving a layout tells "someone else saved since" from "the save failed" by it, and the first wants
a reload rather than a retry. Refused against a server without the `spaces.meta` capability.

## Searching scrollback

`cm grep PATTERN` searches one session, `--space`, `--tag`, or `--all` with an external grep. Each session's
contents are written as plain text, soft-wrapped lines rejoined, to a private directory under the runtime
directory as `SPACE/NAME`, and the command runs once over all of them from inside it, so a match reads as
`work/kitty.12:40: ...`. The directory is removed afterwards. A finished session is searched if it persisted
its output.

The command is `--grep-command`, `CM_GREP_COMMAND`, `[grep] command`, then `rg -n` if installed, then
`grep -n`. cm appends `-e PATTERN --` and the files, passing the pattern as an argument rather than through
the shell, so flags belong in the command: `--grep-command 'rg -i'`. rg is preferred because the gap is
large: 20 sessions of 100000 lines took 16ms with rg and 2.9s with the grep macOS ships, 25ms and 6.6s with
`-i`.

Contents are read a page at a time (`HistoryPage`, capability `history.page`), which holds a session's model
for about 0.5ms a page rather than for the whole render, 68ms at 100000 lines. A page boundary never repeats
or drops a line, through new output or a resize. A walk the scrollback is pruned, cleared, or reset under
starts again once from the top. Against a server without pages it reads one whole `History`.

The exit status is the command's, so 1 means no match; a session that could not be read is named on stderr
and makes it at least 2.

## JSON output

`list`, `info`, `kill`, `forget`, `shelve`, `restore`, `get-env`, `tag`, `bind`, `unbind`, `rename`, `switch`, `wait`, `send`, `run`, `status`,
`doctor`, `config`, `version`, `detach`, `upgrade`, `rebind`, `clients`, `clients list`,
`clients current`, `clients upgrade`, `clients restart`, `space list`, `space move`, and `close` accept
`--json`.

The shape is a contract, defined in `cmd/cm/output.go` rather than by marshalling the wire messages.
Fields are only ever added, never renamed or removed, and a test asserts the exact key set.

```
$ cm list --json | jq -r '.[] | select(.state=="running") | "\(.name) -> \(.cwd)"'
work -> /home/user/projects
```

Details worth knowing when scripting against it:

- An empty list is `[]`, never `null`, so a script can iterate unconditionally. Same for `killed`
  and `errors` in `kill --json`.
- `state` is `running`, `exited`, or `dead`. Prefer it over `exit_code`, which means nothing for a
  dead session, since that outcome is unknown rather than observed.
- `cwd` is empty when the session reported a directory on another host, because acting on a remote
  path locally would open the wrong place or fail. `cwd_uri` still carries the reported value, so a
  caller can distinguish "remote" from "nothing reported".
- `cwd` is absolute, and stays absolute. The `cm list` table abbreviates a path under home to
  `~/...`, but that is a rendering for a person: `~` only expands in a shell, so a Go or Python
  caller handed one would create a directory named `~`. `cm info --field cwd` is absolute for the
  same reason.
- `kill --json` reports partial failure in the payload *and* exits non-zero, so a script can check
  the status without parsing.
- Ordering is stable: oldest first, ties broken by name.
- `active` marks the client someone is using and is set on at most one client per session, so a script
  can take the first match. It is unset on every client until something is typed, which is the state a
  freshly attached session is in, so a caller has to handle "nobody". `cm clients current` exits
  non-zero there rather than printing an empty record.
- `last_input_at` is `null` for a client that has never typed, rather than rendering the epoch. Read it
  alongside `active`, since the mark alone does not say how old it is: a client that last typed days ago
  is active only in the sense that nothing else has typed since.

## Timestamps in JSON

Every timestamp is one field, RFC 3339, in the machine's local zone, and `null` when there is no instant
to report. `created_at` is the exception that is never null, because a session always has one.

They were pairs until recently, a string beside a `_unix` integer, and dropping the integer has one cost
worth knowing because the obvious workaround is silently wrong. jq's date builtins accept only the `Z`
form:

```
$ cm list --json | jq '.[0].created_at | fromdateiso8601'
jq: error: date "2023-11-14T14:13:20-08:00" does not match format "%Y-%m-%dT%H:%M:%SZ"
```

Reaching for `sub("[+-][0-9][0-9]:[0-9][0-9]$";"Z")` to fix that produces a *plausible wrong answer*:
measured against a `-08:00` timestamp it returns 1699971200 where the instant is 1700000000, an
eight-hour error with nothing to indicate it. Use `date` instead, which handles the offset:

```sh
t=$(cm info work --field created_at)
date -d "$t" +%s                                      # GNU
date -j -f '%Y-%m-%dT%H:%M:%S%z' "${t%:*}${t##*:}" +%s  # BSD: %z wants the offset without its colon
```

Local time is deliberate: these are read by a person as often as by a script, and UTC would mean
mentally converting every one of them. The `_unix` twin was the alternative and it made every instant two
fields that could disagree.

## Shell startup

`cm shell-init` prints the completions ahead of the shell integration, so a startup file needs one
cm invocation for both rather than two, at a measured 23ms each:

```
eval "$(cm shell-init zsh)"
```

In zsh that has to come after `compinit`, since the completion half asks the shell to register a
completion function. Where that ordering is awkward, the two halves are separable:

```
cm completions zsh > "${fpath[1]}/_cm"
eval "$(cm shell-init zsh --no-completions)"
```

Caching the output is worth it either way, since both halves are the same bytes on every startup.
Loading the completions twice is harmless.

Session names complete dynamically for every command that takes one, annotated with each session's
state, so it is visible that attaching to a `dead` session will restore it rather than join it.
`kill` drops names already on the command line.

Completion never starts a server. It runs on every tab press, and with none running there is nothing
to complete anyway.
