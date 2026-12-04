# Why ttrpc

cm uses [ttrpc](https://github.com/containerd/ttrpc) with protobuf, generated via
`buf`. The `.proto` files are the contract, so this is reversible: moving to gRPC or
Connect later is a codegen change plus adapting call sites, not a redesign.

## Measured alternatives

A program linking a client and server for both cm services, built on darwin/arm64,
against a 2.5 MB do-nothing baseline:

| Stack | Binary | Over baseline |
| --- | --- | --- |
| ttrpc | 7.2 MB | +4.7 MB |
| Connect | 13.4 MB | +10.9 MB |
| gRPC | 14.8 MB | +12.3 MB |

Size matters more here than in a typical service, though less than the wording above once implied. The
binary re-execs itself as a shim once per session, so a larger binary does cost resident memory per
session, but not one-for-one: text pages are shared and demand-paged.

Measured rather than assumed. Two otherwise identical Go programs, one padded to be 34 MB larger, differed
by **8.6 MB RSS** per process, roughly a quarter of the size difference. An idle `grpc.NewServer()` and
nothing else measures 14.0 MB on disk and 13.1 MB resident. cm today is 24.6 MB on disk with shims at about
6.4 MB resident each.

So the size argument holds in direction and is weaker in magnitude than "every session pays for the whole
binary". At around 20 sessions, linking gRPC unconditionally would cost roughly 70-90 MB resident for a
transport only a remote client would use, which is the reason it is a build-time choice rather than a
runtime flag.

## Reasoning

ttrpc targets exactly this shape: local, trusted, unix-socket RPC between a daemon and
per-workload processes. Running gRPC over a unix socket means paying for HTTP/2 flow
control and windowing on a same-machine byte pipe. Connect is further still from the
use case, since its strengths, browser clients, `curl`-ability, and REST-ish semantics,
are irrelevant to a terminal on a unix socket.

The precedent is direct rather than analogous: containerd uses ttrpc for a daemon
talking to per-workload shims over unix sockets, where the shims outlive the daemon.
That is cm's problem statement with different nouns.

One claim that does **not** hold up, and is worth recording so it is not repeated: ttrpc
does not avoid gRPC as a dependency. It imports `google.golang.org/grpc/status` for
error codes, so gRPC is in the module graph either way. The size win is real; the
dependency-isolation win is not.

## Alternatives ruled out for a specific reason

[grpchan](https://github.com/fullstorydev/grpchan) looks attractive at first: keep gRPC's
generated code and semantics but swap HTTP/2 for a lighter transport. It offers two, and
neither works here. `inprocgrpc` is for a client and server in the same process. Its
HTTP/1.1 transport, per its own README, "supports all stream kinds other than
full-duplex bidi streams".

`Attach` is a full-duplex bidi stream and cannot be anything else: keystrokes flow up
while output flows down, continuously and independently. A half-duplex approximation
would mean not being able to type while output is streaming.

The goal behind considering it, gRPC-like semantics without HTTP/2, is what ttrpc already
provides. It reaches that by not being gRPC rather than by replacing gRPC's transport.

## Costs accepted

- Small community and thin documentation. It is, in practice, the containerd RPC
  library.
- No HTTP/2, so no `grpcurl`, no server reflection, and no browser or `curl` access.
  Debugging the wire means writing Go.
- Remote access would work, since `Serve` takes any `net.Listener`, but authentication
  would be ours to build rather than inherited from gRPC's credential ecosystem. cm
  treats SSH as the remote story, so this is the decision most likely to be revisited
  if that changes.

## Verified before adopting

A throwaway program exercised the generated stubs for both services over a real unix
socket: a unary call, a server-streaming `Subscribe` starting from a non-zero sequence,
and a bidirectional `Attach` with interleaved keystroke round-trips. It also confirmed
that `Open.resume_from_seq` distinguishes absent from present, which the resume path
depends on to tell a fresh attach from a reconnect.

## A handler must not trigger its own server's shutdown

ttrpc decides whether a connection is idle by a state it recomputes only when the connection's write
loop next wakes from its `select`. While a connection's only request is still inside its handler, the
recorded state is therefore still *idle*, even though a call is plainly in flight. `Server.Shutdown`
closes idle connections, so a handler that starts its own server's shutdown races its own reply, and
the caller sees `ttrpc: closed` for work that completed.

The shim's `Shutdown` did exactly that: it closed the channel `Serve` waits on, and `Serve` went
straight to `srv.Shutdown`. Measured by widening the gap with a 50ms sleep between closing the channel
and returning, which took a `shutdownShim` call from 0 failures in 30 to 30 in 30. The shim was
confirmed gone every time the error came back, which is what made it damaging: the shell is signalled
before the reply, so the work happens and the report says it did not. `cm doctor --repair` took the
error as failure and printed "did 0 things" after reaping an orphan.

The fix is to signal the exit on a short timer rather than inline, so the reply is on the wire first.
50ms covers one local socket write and is generous rather than tuned: nothing waits on it, since the
process is already leaving and its shell is already signalled, so erring long is free while erring
short brings the lost reply back.

Callers still tolerate the error rather than relying on that alone, because a shim outlives the server
that spawned it and an upgraded server still talks to shims from the old build. `isTransportClosed`
marks those three places, in `cm kill` and in `cm doctor --repair`. The reasoning that makes it safe is
narrow and worth restating wherever it is used: the transport carries the *reply*, not the shutdown, so
by the time a reply can be lost the shell has already been signalled.

## Conventions

Services are named `Shim` and `Server`, not `ShimService`. The ttrpc generator appends
its own suffix, so buf's `SERVICE_SUFFIX` rule would yield `ShimServiceService` and
`RegisterServerServiceService`. `buf.yaml` documents both lint exclusions.

## The transport seam

`internal/transport` sits between cm's RPC logic and the wire protocol. Nothing above it names a
transport: every `ttrpc.` reference outside that package is gone, down from 14 across five files.

The seam is over construction rather than over calls, which the generated code forces.
`protoc-gen-go-ttrpc` and `protoc-gen-go-grpc` emit different, incompatible service interfaces for the same
proto, each embedding its own stream type, so no single interface can describe both. What they share is the
plumbing around them: build a server, register, serve, shut down; dial, get a typed client, close.

This was only cheap because of something worth recording: cm's handlers use typed `Send`/`Recv`
exclusively and never the transport's `SendMsg`/`RecvMsg`. Those appear in one test fake and nowhere else,
so the stream types were already nearly portable.

`DialShim` is fixed to ttrpc and deliberately not swappable. The server-to-shim hop is a local unix socket
by construction, so there is no remote case to serve, and the shim is the process that multiplies per
session, which is where a heavier transport's memory cost would land.

## Reaching a server on another machine

A client dials a program instead of a socket, and the program is `ssh host cm server proxy`, which
connects to the remote's own socket and shuttles bytes to its stdio. `transport.DialCommand` builds the
connection and `transport.DialServerVia` returns the same `serverv1.ServerClient` a local dial does, so
nothing above the transport can tell the difference.

This costs no protocol change, and that is measured rather than assumed: `ttrpc.NewClient` takes a
`net.Conn`, and the only unix-specific code in ttrpc v1.2.9 is `unixcreds_linux.go`, a server-side
credentials handshaker cm does not use. A pair of pipes is as good a client connection as a socket.

Authentication is why this shape and not another. cm has none of its own, and building it is what the
gRPC note below defers; a tunnel borrows ssh's instead, so remote access needs no listener, no
certificates, and no new trust decision. "A cm that listens on the network" in `docs/ideas.md` is the
thing this deliberately is not.

A cm subcommand rather than `ssh -L` forwarding the socket, for two reasons that are not stylistic. A
forward is established before anything runs on the remote, so nothing there can start a server, and it
needs the remote's socket path, which costs a round trip to learn. Running cm on the remote gets both for
free: it knows its own paths, and `--start` reuses the same `ensureServer` a local command uses.

The connection completes a one-line handshake before it is usable, `cm-proxy <protocol> <version>`, so a
successful dial means a server answered rather than a process started. Without it the only signal is the
first RPC failing, and the client's reconnect loop reads a successful dial as a reason to keep waiting: a
mistyped hostname would be waited on forever instead of reported. The protocol number is separate from
cm's version, so upgrading one machine at a time stays possible, and a mismatch is a refusal naming both.

Measured on this machine, over ssh to localhost:

| | |
|---|---|
| ssh connect, remote proxy, and handshake | 153-169ms |
| unary round trip, steady state | 592-677us |
| unary round trip over a local unix socket | 17.8us |
| a fresh ssh connection | 137ms |
| an ssh command through an existing `ControlMaster` | 10-20ms |

So the link costs about 35 times a local call and is still well under a millisecond, while *connecting*
costs more than everything else put together.

**One shared connection per target**, which is what turns that around. cm passes `ControlMaster=auto` with a
`ControlPath` of its own and `ControlPersist`, so the first command opens a connection and the rest use it
until it has been idle a minute. Measured end to end, `cm ls --remote` against a sandboxed server on
loopback:

| | |
|---|---|
| first command, connection and all | 170ms |
| each one after it | 60-70ms |
| an ssh round trip through the master | 10-20ms |
| the same, running a full remote cm | 40-50ms |

The last two rows are the point: with the connection shared, the link is about 15ms and the rest is *two cm
startups*, the local one at about 20ms and the remote one at about 30ms. Making a short remote command
faster than roughly 65ms therefore means not starting a remote cm per command, which is the resident-proxy
shape `docs/ideas.md` rejects, rather than anything about ssh.

cm computes the socket name itself rather than using ssh's `%C`, and that is the difference between having
this and not: `%C` is a 64-character hash, which under a runtime directory already 55 bytes on macOS gives a
124-byte path against the 103 a unix socket allows. Eight bytes of the same hash fit in 68. A directory that
would still overflow turns multiplexing off rather than producing a path that fails at `bind` with an opaque
`EINVAL`.

Two consequences worth knowing. cm's `-o ControlPath` overrides one the user's ssh config may set, so cm
keeps its own master rather than joining theirs: finding theirs means parsing their config or paying an
`ssh -G` per invocation, and a second master for one host costs a process while guessing wrong costs
correctness. And a master outlives the command that made it by `ControlPersist`, so an ssh process holding a
connection exists for a minute after the last cm command. Both are why `--ssh-command` exists.

**`--ssh-command` replaces ssh**, as a command line rather than a program, because the useful overrides are
several words: `kitten ssh`, which does its own connection reuse, or an `ssh -F` naming another config. It
is split on whitespace with no shell quoting, which is a limit rather than an oversight: a shell parse would
invite quoting bugs into an argv that reaches a process, for a case nobody has yet.

Whatever is configured still receives cm's own ssh options, so it has to accept them and has to pass bytes
through unaltered. A wrapper that allocates a pty corrupts the protocol rather than failing, and the banner
is what makes that survivable: the first connection reports "expected a cm proxy, got ..." instead of a
session that behaves strangely later.

**Both ends need a build with `cm server proxy`.** There is no older-remote story and cannot be one: an
older cm has no proxy at all, so nothing there can serve the connection. The protocol number in the banner
covers two *proxies* that disagree, which is a later problem; a cm predating the subcommand rejects the argv
before any of that code runs, and cobra's words for that are `unknown flag: --start` or `unknown command
"proxy"`, which send the reader looking for a typo in something they did not type. So the dialer recognises
those and adds a line naming the real cause. Matching on another library's message text is acceptable only
because the hint is additive: a false positive costs one sentence.

**What crosses, and what does not.** A remote attachment is a local terminal and a remote session, so each
thing an attachment needs comes from wherever it actually lives. The terminal's size, its raw mode, the
detach and prefix keys, the graphics probe and every query reply stay here, because they are about the
terminal. The session's directory and environment come from the far end: an unset `--dir` is sent empty so
the remote server decides, which in practice means `$HOME`, since the server is started by the proxy over
ssh and a shim inherits the server's directory. Measured both ways, because an already-running server makes
it look otherwise: a server started by the proxy has cwd `$HOME` and its sessions land there, while one
started by hand in some directory puts its sessions in that directory.

Both rules live in one function each, `globals.sessionDir` and `globals.sessionEnvFor`, and that is a
correction rather than tidiness. `cm attach` and `cm run` build their own `Open`, nothing made the two agree,
and the rules had been applied to attach only: a `cm run --remote` session started in *this* machine's working
directory and was handed this machine's entire environment, the local `CM_RUNTIME_DIR`, an `SSH_AUTH_SOCK`
naming a socket that exists only here, and whatever credentials the calling shell had exported. Found by
reading `env` inside a session `cm run --remote` had created rather than by reasoning about the code, which is
the only reason it was found at all. The same shape as the `--tag` bug, which worked everywhere except
`--no-attach` for exactly this reason.

The environment takes sshd's posture rather than this client's: `sessionenv.CrossHostVars` is `TERM`,
`COLORTERM`, `TERM_PROGRAM`, `TERM_PROGRAM_VERSION`, and the locale variables that ssh's own `SendEnv`
forwards. Nothing else. A shell on another host builds its own `PATH` and `HOME`, and forwarding this one's
would put a macOS `PATH` in front of a Linux shell. `TERMINFO` is excluded deliberately, since it names a
directory here, and so is everything naming a socket: `KITTY_LISTEN_ON`, `SSH_AUTH_SOCK`, `DISPLAY`. A
kitten inside a remote session therefore cannot reach the local kitty, which is a known limit rather than a
bug to fix; kitty's own ssh kitten is what solves it for anyone who needs it. The agent is the exception,
and has a section of its own below. What a remote attachment *records* for `cm get-env` drops the same
sockets, `sessionenv.LocalOnlyVars`: it once handed a Linux shell macOS launchd's agent path.

One variable goes the other way, and it is the only thing cm supplies rather than forwards: `CM_CLIENT_HOST`
holds the name of the machine whose client created or last attached the session, and is set only when that
machine is not the one the session is on. Without it a remote shell has no way to know it is being watched
from somewhere else, since the server keeps only an allow-list of its own environment, without `SSH_CLIENT`,
`SSH_CONNECTION` or `SSH_TTY`, so a shim cannot inherit them, and the symptom is a prompt on `work` that reads exactly like a local one.

A claim rather than an observation, which is the opposite of `SSH_CONNECTION`. sshd reports the socket it
accepted because it cannot trust what a client says about itself; cm's client is the user's own process, so a
client that lied here would be lying to that user's prompt. What the claim buys is a *name*: it survives a
reconnect, where an ssh source port does not, and it is the same under any transport, so a future gRPC
transport fills the same variable rather than introducing a second concept. An observed peer address is
`docs/ideas.md`, not this.

Presence is the signal, so the variable is omitted rather than set to a placeholder when `os.Hostname` fails.
That requirement came from measuring a real prompt: starship 1.26.0's `hostname` module tests whether a name
is set and not what it holds, and its `detect_env_vars` is an `AND` with `ssh_only` rather than an `OR`, so
the config that works is

```toml
[hostname]
ssh_only = false
detect_env_vars = ["SSH_CONNECTION", "CM_CLIENT_HOST"]
```

with `ssh_only` off, not on. Exact parity, because `ssh_only`'s own detection on that version is
`SSH_CONNECTION` alone: `SSH_CLIENT` and `SSH_TTY` each show nothing. The value is `os.Hostname` verbatim,
domain included, since every prompt already has its own trimming setting and a cm that trimmed first would
leave no way back to the full name.

It is in `sessionenv.DefaultCapture`, which buys two things beyond being recorded. `cm get-env` retires it
when the same session is attached on the host itself, through the same removal machinery that retires a dead
`KITTY_LISTEN_ON`. And a server started from a shell inside a remote session drops it instead of handing it
to every session created afterwards, even though `sessionenv.ServerKeep` keeps cm's own prefix: that is the
`SSH_CLIENT` incident with a different name on it.

`Open.inside_session` is not sent to a remote server. It names a session on the *local* one, so remotely it
resolves to nothing or, worse, matches an unrelated session and stops it attributing its own output to
itself. Clearing it is also what makes the local parent hear about the client, which reads backwards: a client
announces itself over its own output exactly when its `Open` named no parent, since that is the case no server
knows about. So the detach key reaches a `--remote` client nested in a local session over the pty instead of
through an RPC. See "A client on another host announces itself instead" in [architecture.md](architecture.md).

**A dropped link is a server restart.** The client's reconnect loop calls `Options.Dial` once per attempt,
so an ssh that dies arrives as a dial that failed, which is a state that path already handles: the outage
notice, the resume from `lastSeq`, the repaint when the notice clears. Verified by killing the client's ssh
while attached, in a throwaway terminal: the window kept its contents, a new ssh replaced the dead one
inside the quiet period with no notice shown, and typing worked immediately afterwards.

Starting a server on the far end is the first dial's job and no later dial's. `remoteDialer` passes
`--start` once; a reconnect does not, so an outage cannot resurrect a server that `cm server stop` has just
stopped on the remote. The client's own recovery path asks explicitly through `StartServer` when its policy
allows, which is the same division the local client has, and the two commands are distinguishable in `ps`.

**Completion asks the remote, and is bounded.** A completion under `--remote` offers the remote's session
names whether or not a connection is already shared, and never this machine's. The names a completion offers
are read as the things the command will act on, so the wrong host's session landing in a `cm kill` is a
mistake the user cannot see they are making; being slower is a smaller cost than being wrong.

Measured on loopback: 20ms locally, 60ms against a remote whose connection is shared, 170ms when it has to
open one. Opening one is not wasted, since the master it leaves behind is what the command being typed will
then use, so a tab press warms the connection for the command after it.

What is bounded is the keystroke, not the step: `completionTimeout` is five seconds and covers the connection
and the request together. That is long enough for a fresh ssh to a far host and short enough that an
unreachable one is an empty completion rather than a frozen prompt. Verified against an unroutable address,
where TCP hangs rather than failing: it gave up after 5.02s. A shorter bound would have to give up on hosts
that are merely slow, which is the failure being avoided.

A completion never asks the remote to *start* a server. Completing a name is a question, and starting a
server is not part of asking it.

Five ssh options are passed because each prevents something that would otherwise be rare and
baffling rather than a clean failure. `-T`, because `RequestTTY` in a user's config overrides ssh's
no-pty default and a pty's line discipline rewrites `\n` as `\r\n`, corrupting every message. `-e none`,
because ssh acts on `~` after a newline and this stream is arbitrary binary, so a message containing
`\n~.` would kill the link from inside. `BatchMode=yes`, because a passphrase prompt reads and writes
`/dev/tty` directly, bypassing the pipes and landing on the terminal an attached client is painting.
`ServerAliveInterval`, so a link dropped by a NAT or a sleeping laptop is an error rather than a
hang in an attachment that looks live and answers nothing. And `ConnectTimeout=10`, so a host that is
down fails one attempt quickly while the reconnect loop keeps retrying: measured against a blackholed
address, 75.07s without it (darwin's TCP timeout, cut to 30s by the proxy's banner timeout) and 10.06s
with it.

The child's stderr is captured rather than inherited or discarded, and both alternatives have incidents
behind them: an inherited stderr is a second writer to a terminal cm owns, and a discarded one made every
way a server can fail to start look identical. It is held as an `*os.File` rather than an `io.Writer`,
because os/exec creates a copying goroutine for anything else and `Wait` then waits for every process
holding that pipe rather than for the child. Measured at 8.01s for a grandchild with eight seconds left
to live, after the child had already been killed; an ssh with a `ProxyCommand` or `ProxyJump` is exactly
that shape.

**The ssh agent follows whoever is typing.** A session on a shared host is driven from more than one
laptop in turn, the agent with the keys is on whichever laptop that is, and a program started under one of
them, an editor or a coding agent, has its `SSH_AUTH_SOCK` fixed for life. So a session created without an
agent of its own, which is every session created from another machine, is born with `SSH_AUTH_SOCK` naming
`agent-<id>.sock` in the runtime directory, and the server keeps that path a symlink to the agent of the
client that typed last. Every agent request connects afresh, so a program started before a switch reaches
the new agent on its next request. Typing is the signal for the reason it is for `cm clients`: it is the
only one that names a window. Followers are never followed. A driver with no agent leaves the session with
none rather than borrowing another client's, which would put an approval prompt in front of nobody. The
link is pointed before the shell starts, since shell startup files choose an agent once.

The agent a remote client offers is the one sshd forwarded for its connection, and only the far end can see
it: sshd puts it in the environment of the command it runs, which is the proxy. So the client runs the
proxy as `env CM_REPORT_AGENT=1 cm server proxy` and the banner carries `agent=<path>`. The variable rather
than a flag because an older proxy ignores an unknown variable and refuses an unknown flag; and only when
asked, because an older client reads anything after the protocol number as the version and gives up on a
line past about 74 bytes.

That this needs cm's own master to be keyed was found the hard way. **A session through a `ControlMaster` is
forwarded the agent if and only if the master was opened with `ForwardAgent`**, and it is the master's agent
that is forwarded, whatever the session asks for. Measured with OpenSSH 10.5 against a Linux host: a master
opened with `ForwardAgent=no` gives a session asking for yes no `SSH_AUTH_SOCK` at all, and one opened with
yes forwards to a session asking for no. cm's master for that host had been up eight hours when
`ForwardAgent yes` was added to the user's config, and attached clients keep a master alive past
`ControlPersist` indefinitely, so no session there ever saw an agent. Passing `-o ForwardAgent=yes` would
have changed nothing.

So an interactive remote attachment keys its master on `ssh -G` for the target, about 10ms and no network,
plus the local `SSH_AUTH_SOCK`: a config change or another agent is a different master rather than a stale
one, and the windows from one laptop still share one connection. A config that says `ForwardAgent no` keeps
the ordinary shared master, since there is no agent for a stale one to be missing. An `--ssh-command` that
is not plain ssh is not asked for `-G`, since `kitten ssh -G` may connect, and gets a connection of its own
with `ControlPath=none`: 0.26 to 0.32s against 0.01s through a master, to a host on the same LAN.

cm does not turn forwarding on. Whether a host gets the agent is the user's ssh config, as it is for a plain
`ssh`, and a host without `ForwardAgent` gets a session with a link that leads nowhere.

**Other sockets follow the same way.** `[[remote.forward]]` lists local sockets an interactive attachment
brings to the far end, each named there by a variable: `fnox forward serve`'s socket as
`FNOX_FORWARD_SOCK`, so `fnox` in a session on a host with no password manager reads allowlisted secrets
from the laptop driving it. A list rather than fnox settings, because nothing in the mechanism is
fnox's, and gpg-agent's extra socket has the same shape. The agent stays separate: ssh forwards it itself.

- Each forward is `ssh -R /tmp/cm-fwd-<random>.sock:<local>` on the attachment's connection, and the paths
  go to the server in `Open.forwards`. The client names the far path, so it cannot be in a directory the
  client has not seen; sshd creates the socket 0600. Fresh per connection because sshd leaves the file
  behind, and with `StreamLocalBindUnlink no`, its default, will not bind that path again.
- A connection carrying a forward never uses a master, cm's or the user's (`ControlPath=none`): a `-R`
  through a master is set up by the master and lives as long as it does, on a connection another client
  may own. That costs a full connection per attach and reconnect, 1.7 to 2.1s to an EC2 host through an
  Instance Connect `ProxyCommand`. `ExitOnForwardFailure=no`, so a refused forward costs that socket, not
  the attachment.
- The server gives each variable a link, `fwd-<id>-<VAR>.sock`, and points it at the driving client's
  socket exactly as the agent link is pointed. It follows only a socket owned by its own user at an
  absolute path, so a forward sshd failed to bind, or another user's socket squatting the path in `/tmp`,
  is not followed. A client's socket file is removed when it leaves.
- A local socket that is not there is not forwarded, so a session created while nothing serves it is born
  without the variable. That differs from the agent on purpose: fnox fails every forwarded secret through
  a dead socket instead of resolving it locally. A later client's forward still reaches such a session
  through `cm get-env`, which records the link for a client offering it and leaves it out otherwise.
  Checked with `stat`, not a connection, since `fnox forward serve` logs a failed request for a
  connection that sends nothing.

Measured against chancez-dev (OpenSSH, `StreamLocalBindUnlink no`) with `fnox forward serve` from fnox
058e559 on the laptop: a session created through cm read an allowlisted secret, and kept reading it after
a second and then a third client attached, typed, and took the link.

### Attachments whose client is gone

A stream can outlive its client. sshd sends no probes unless `ClientAlive` is configured, and its default is
off, so when a laptop sleeps or a NAT drops the link the far `cm server proxy` keeps running and the server
keeps the attachment: its share of the client count, any leadership, and the forwarded sockets that are
removed only on detach. Measured after a 1h13m sleep: four attachments listed for one client and 24 socket
files in `/tmp`. TCP keepalive ends such a connection after about two hours on Linux, and nothing ends one
sooner on the sshd side.

Two things drop them, because a client either comes back or does not:

- **`Open.client_instance`**, random per client and the same on every reconnect. An Open carrying one drops
  every other attachment with the same value, in any session, before the new one reserves a size. A
  process holds one attachment at a time, so any other is a stream the client has left. Per client rather
  than per pid, since one server's clients run on several machines.
- **`Open.heartbeat_ms`**, the interval at which the client promises a `Heartbeat`, 15s. The server drops
  an attachment it has heard nothing from for four intervals, checked once per interval, so a vanished
  client is gone within 75s. Sent from a goroutine of its own, so a client whose loop is held by the picker
  or blocked on a slow terminal still beats. An older client declares nothing and is never timed out; an
  older server ignores the event.

Both detach from outside the attachment's own loop, which may be blocked sending to the dead stream until
the connection fails. That loop leaves without sending anything once it wakes.

### A changed login on the host

A process keeps the supplementary groups of the login that started it, and only root can change them.
Everything cm runs on a host descends from one sshd login: a session from the server, the server from the
`cm server proxy --start` that started it, the proxy from cm's master. So `usermod -aG docker` reaches
nothing cm runs. Observed on chancez-dev (Ubuntu 24.04): a fresh ssh had groups `27 988 1001`, while the
server, stopped and restarted after the change, came back 0.55s later through the old master with
`27 1001`, as did every shim.

`cm server restart --remote HOST` closes this machine's masters to the host (`ssh -O exit`: the plain one
and the one keyed for this shell's agent), runs `cm server restart` on the host over `ControlPath=none`, and
prints the `stale-login` findings that remain. Masters go first, so a reconnecting client or a one-shot
command cannot start the replacement through the old login. Measured with a sandboxed server started under
`setpriv --groups=27,1001`: the replacement had `27 988 1001`, and the session it inherited was reported.
Attached clients reconnect as for any restart, and their holds open a fresh master.

`cm doctor` reports `stale-login` for the server and for each running shell whose groups differ from the
group database, which is what initgroups gives a fresh login. Linux only, from `/proc`. A running shell
cannot be fixed: `cm shelve` then `cm restore` replaces a persisted session's shell with one from the
current server, measured to carry the new group; any other session has to be replaced by hand.

Not reached:

- A master keyed for another shell's `SSH_AUTH_SOCK` or ssh config, which this shell cannot name. It only
  matters if it starts a server, which it does on its first dial when none is running.
- `systemd-run --user` was considered for starting the server outside any ssh login, and rejected: the user
  manager on chancez-dev had started at 21:51 with `27 1001` and keeps its groups until every login ends,
  which cm's own master prevents.
- A group granted by PAM at login (`pam_group`) is not in the database, so a process holding one is reported
  as having an extra group.

### Ports go the other way, on the shared connection

`local_forwards` under `[remote.hosts.NAME]`, and
`cm forward HOST PORT` at runtime, make a port on the host reachable on this machine's localhost, `ssh -L`:
a dev server on chancez-dev:3000 at localhost:3000. The opposite of a socket forward in both respects that
shaped the design. The listener is here and the person using it is here, so nothing follows a driver and
the server never hears of it. And a port binds once per machine, so it cannot be per attachment: a `-L` on
each attachment's connection binds for the first window, fails quietly for the rest, and goes when the
first window closes while the others are open.

So forwards live on the plain shared master, the one `cm ls --remote` uses, and every attachment holds it:

- An attachment's own connection is keyed or dedicated whenever the agent or a `[[remote.forward]]` socket
  is forwarded, so it may never touch that master, which would then expire `ControlPersist` after the last
  short command with windows still open. After each dial the client runs three things in order. `ssh ...
  -- true` with `ControlMaster=auto` opens the master if none is open. `ssh -O forward -L` asks it for each
  forward, one per command, since a refused one stops the command there. And `ssh -o ControlMaster=no ...
  -- cat`, whose stdin is a pipe only the client holds, keeps a session on the master until the client
  exits. Redone after every dial, because a master ends with the link.
- The opener carries no forwards, because it races: six started together against one host and five ran
  unshared, `ControlSocket ... already exists, disabling multiplexing`. Unshared, `true` exits and costs
  nothing; a loser carrying `-L` would hold the ports on a connection that ends with its own window. `-O`
  never connects on its own, and a holder never becomes the master.
- `-N` cannot hold a master. Through one, OpenSSH 10.5 ignores it and opens a login shell, and as the
  command that opens the master it returns once the master is backgrounded.
- Every ssh cm runs to a remote, the proxy included, is in a session of its own (`Setsid`). A master stays
  in the session of the ssh that forked it, which is the window's when cm runs in one, and closing that
  window hangs it up. Measured both ways: with the master opened by a window's attachment, closing it made
  the second window's holder exit 255 at the same moment; with it opened by `cm --remote dev list` in a
  shell window, it was gone 4s after that window closed, with the other window still attached.
- A port already taken here costs that forward and nothing else. `-O forward` exits 255 with "Port
  forwarding failed"; an attachment logs it to the client log, `cm forward` reports it. A forward the
  master already has succeeds, which is what lets every window ask for the same list.

Measured with two windows attached to chancez-dev, each on a dedicated connection carrying a
`[[remote.forward]]` socket: the port answered 78s after the first window closed, and stopped within
`ControlPersist` of the last one closing. A holder costs 2.9 MB here for its ssh and 1.7 MB there for its
`cat`; the sshd connection process belongs to the master and is shared. A forwarded TCP connection that is
still open is a channel too, so it also keeps the master past the last window.

Cancelling by local port needs cm's own list. ssh cancels a forward only when given it exactly as it was
added, and has no request that lists a master's forwards: measured with OpenSSH 10.5, a forward added as
`47050:localhost:22` is not cancelled by `47050:x:1`, nor `47051:localhost:22` by
`localhost:47051:localhost:22`, and each answers "port not forwarded" with exit 0. So every forward cm sets
up, from `cm forward` or a window's hold, is written in full to `ssh-<hash>.forwards` beside the control
socket, last write per port winning, and `cm forward --cancel dev 8080` cancels what is recorded for 8080.

No master outlives `ControlPersist` for a forward's sake, `cm forward` included. cm cannot tell whether a
forward is in use, and a master kept for one is an ssh process and a listening port that outlive every
window, which nobody remembers opening. So `cm forward` run with nothing attached lasts `ControlPersist`.

`LocalForward` in `~/.ssh/config` already applies to cm's connections, and is clean only while attachments
share one master. With the agent keyed or a `[[remote.forward]]` configured, each attachment takes its own
connection, so a fixed `LocalForward` binds for the first window only and goes with it.

### Why there is no gRPC implementation yet

Attempted, and stopped at a real obstacle rather than a matter of effort. `protoc-gen-go-grpc` generates
stubs that assume the message types live in the same Go package. Generating both stub sets into one package
is a redeclaration error, since both emit `ShimClient`, `NewShimClient`, and a `Subscribe` stream type;
remapping the gRPC package means the stubs no longer see the messages. The plugin has exactly one option,
`require_unimplemented_servers`, so there is no supported way to split stubs from messages.

The ways through all have real cost. Generating the messages twice duplicates about 3,500 lines, and worse,
`Service.Attach` takes `*serverv1.AttachRequest` while a gRPC handler would take a different Go type for
the same wire message, so every handler would need conversion or generics -- exactly the code the seam
exists to leave alone. A separate `.proto` per transport means duplicate protos or a build step rewriting
`go_package`. Patching the generated file to import the messages is the smallest change and is a codegen
hack that breaks on plugin updates.

None of that is worth paying before there is a concrete need. `cm attach` over SSH already covers remote
use without a second transport, which was part of the original reasoning.

### Benchmarks

`internal/transport/bench_test.go` measures the transport in isolation, serving a do-nothing service so the
numbers describe the wire rather than a pty, an emulator, and sqlite. On an M3 Max:

| | ns/op | allocs/op | notes |
|---|---|---|---|
| raw unix socket round trip | 2,400 | 0 | control, no RPC |
| unary round trip | 17,800 | 34 | what `list` and `report` cost |
| unary with 4 KiB payload | 20,900 | 34 | 196 MB/s |
| stream, 256 x 4 KiB | 1,295,000 | 1,588 | 810 MB/s |
| open a stream | 18,700 | 36 | paid per attach |

The raw socket row is the point of including a control: it puts the RPC cost in perspective, showing ttrpc
adds about 14.5us over the socket itself rather than leaving 17.8us as a number with no scale.

4 KiB is one pty read, taken from `ptyReadSize` rather than picked, so the throughput figures describe
messages cm actually sends.
