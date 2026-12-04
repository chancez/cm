package server

import (
	"bufio"
	"context"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/chancez/cm/internal/capability"
	"github.com/chancez/cm/internal/sshagent"
	"github.com/chancez/cm/internal/store"
)

// fakeAgent listens on a unix socket and answers each connection with its name, which is all a test needs
// from an agent: which one a connection reached.
func fakeAgent(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("Listen(%s) error = %v", path, err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(name + "\n"))
			conn.Close()
		}
	}()
	return path
}

// agentReached connects to path the way an ssh client does for each request, afresh, and reports which
// agent answered, or "none".
func agentReached(path string) string {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return "none"
	}
	defer conn.Close()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return "none"
	}
	return line[:len(line)-1]
}

// agentSession adopts a session with an agent link and returns it with a clock the test advances by hand,
// so who typed last is stated rather than raced.
func agentSession(t *testing.T) (mgr *Manager, sess *Session, link string, tick func()) {
	t.Helper()
	var st *store.Store
	mgr, st, _ = newTestManager(t, nil)
	rec := startShimFor(t, shimConfigFor("agent", "sleep 30"))
	rec.LogPath = "/unused"
	rec.State = store.StateRunning
	recordSession(t, st, rec)
	if err := mgr.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	sess, live := mgr.Get("agent")
	if !live {
		t.Fatal("session not adopted")
	}

	link = sess.linkPath(sshagent.EnvVar)
	sess.mu.Lock()
	now := time.Unix(1_700_000_000, 0)
	sess.clock = func() time.Time { return now }
	sess.mu.Unlock()
	if link == "" {
		t.Fatal("an adopted session has no agent link")
	}
	return mgr, sess, link, func() {
		sess.mu.Lock()
		now = now.Add(time.Second)
		sess.mu.Unlock()
	}
}

// attachWithAgent attaches a client that offers agent, the way Service.Attach does.
func attachWithAgent(t *testing.T, sess *Session, pid int32, agent string, readOnly bool) attachment {
	t.Helper()
	tok := sess.reserveClient()
	sess.noteClientIdentity(tok, "v1", pid, capability.Set{})
	if readOnly {
		sess.markReadOnly(tok)
	}
	sess.noteClientSockets(tok, agent, nil)
	att, err := sess.attach(nil, tok)
	if err != nil {
		t.Fatalf("attach() error = %v", err)
	}
	return att
}

// The session's agent is the agent of whichever client typed last, and a program holding the link from
// before a switch reaches the new one. That is the requirement: two laptops drive one session in turn, and
// an editor or a coding agent started under the first keeps its SSH_AUTH_SOCK for life.
//
// Through real sockets rather than by reading the link, because what matters is where a connection made
// through the path lands, and agentReached dials it afresh each time exactly as an ssh client does.
func TestSessionAgentFollowsTheClientThatTypedLast(t *testing.T) {
	_, sess, link, tick := agentSession(t)
	dir := shortTempDir(t)
	laptop, dune := fakeAgent(t, dir, "laptop"), fakeAgent(t, dir, "dune")

	first := attachWithAgent(t, sess, 1001, laptop, false)
	if got := agentReached(link); got != "laptop" {
		t.Errorf("with one client attached, the session reached %q, want laptop", got)
	}

	// Nobody has typed, so the newest attachment is the best evidence of who is here.
	second := attachWithAgent(t, sess, 1002, dune, false)
	if got := agentReached(link); got != "dune" {
		t.Errorf("after a second client attached, the session reached %q, want dune", got)
	}

	tick()
	sess.noteClientInput(first.token)
	if got := agentReached(link); got != "laptop" {
		t.Errorf("after the first client typed, the session reached %q, want laptop", got)
	}

	tick()
	sess.noteClientInput(second.token)
	if got := agentReached(link); got != "dune" {
		t.Errorf("after the second client typed, the session reached %q, want dune", got)
	}

	// The driver leaving hands the agent to the client still there, rather than leaving a link to a socket
	// sshd is about to remove.
	sess.detach(second)
	if got := agentReached(link); got != "laptop" {
		t.Errorf("after the driver detached, the session reached %q, want laptop", got)
	}

	// And the last one leaving takes it away.
	sess.detach(first)
	if got := agentReached(link); got != "none" {
		t.Errorf("with nobody attached, the session reached %q, want none", got)
	}
}

// A follower never becomes the agent, whatever it offers and however recently it arrived: it drives
// nothing, so its agent is not the one the person at the keyboard means.
func TestSessionAgentIgnoresAFollower(t *testing.T) {
	_, sess, link, _ := agentSession(t)
	dir := shortTempDir(t)
	laptop, watcher := fakeAgent(t, dir, "laptop"), fakeAgent(t, dir, "watcher")

	attachWithAgent(t, sess, 1001, laptop, false)
	attachWithAgent(t, sess, 1002, watcher, true)
	if got := agentReached(link); got != "laptop" {
		t.Errorf("after a follower attached, the session reached %q, want laptop", got)
	}
}

// A driver with no agent leaves the session with none, rather than sending its requests to another
// laptop's agent, where an approval prompt would wait in front of nobody.
func TestSessionAgentIsTheDriversOrNone(t *testing.T) {
	_, sess, link, tick := agentSession(t)
	laptop := fakeAgent(t, shortTempDir(t), "laptop")

	attachWithAgent(t, sess, 1001, laptop, false)
	bare := attachWithAgent(t, sess, 1002, "", false)
	tick()
	sess.noteClientInput(bare.token)
	if got := agentReached(link); got != "none" {
		t.Errorf("with a driver offering no agent, the session reached %q, want none", got)
	}
}

// A session created with no agent of its own is given its link, already pointed at the creating client's
// agent before the shell starts, since a shell's startup files decide on an agent once. A session that
// inherited an agent keeps it, which is what a local session had before.
func TestPrepareAgent(t *testing.T) {
	mgr, _, dirs := newTestManager(t, nil)
	laptop := fakeAgent(t, shortTempDir(t), "laptop")

	remote := OpenOptions{id: "remote1", Env: []string{"TERM=xterm-kitty"}, SSHAgent: laptop}
	link := mgr.prepareAgent(&remote)
	if want := dirs.AgentSocket("remote1"); link != want {
		t.Errorf("prepareAgent() = %q, want %q", link, want)
	}
	if want := []string{"TERM=xterm-kitty", "SSH_AUTH_SOCK=" + link}; !slices.Equal(remote.Env, want) {
		t.Errorf("Env = %q, want %q", remote.Env, want)
	}
	if got := agentReached(link); got != "laptop" {
		t.Errorf("before the shell started, the link reached %q, want laptop", got)
	}

	local := OpenOptions{id: "local1", Env: []string{"SSH_AUTH_SOCK=/tmp/own"}, SSHAgent: laptop}
	if link := mgr.prepareAgent(&local); link != "" {
		t.Errorf("prepareAgent() for a session with its own agent = %q, want none", link)
	}
	if want := []string{"SSH_AUTH_SOCK=/tmp/own"}; !slices.Equal(local.Env, want) {
		t.Errorf("Env = %q, want %q", local.Env, want)
	}
	if _, err := os.Lstat(dirs.AgentSocket("local1")); err == nil {
		t.Error("a link exists for a session that keeps its own agent")
	}
}

// What a remote client records for `cm get-env` names the link, not the socket on its own machine, which
// is how `cm get-env` handed a Linux shell a macOS launchd path.
func TestAgentEnvNamesTheLink(t *testing.T) {
	_, sess, link, _ := agentSession(t)
	sent := map[string]string{"TERM": "xterm-kitty"}
	got := sess.agentEnv(sent, nil)
	want := map[string]string{"TERM": "xterm-kitty", sshagent.EnvVar: link}
	if !maps.Equal(got, want) {
		t.Errorf("agentEnv() = %v, want %v", got, want)
	}
	if !maps.Equal(sent, map[string]string{"TERM": "xterm-kitty"}) {
		t.Errorf("agentEnv() changed the map it was given: %v", sent)
	}
}

// A link a stopped server left for a session nobody holds is removed, and a live session's is kept.
func TestReconcileSweepsAgentLinks(t *testing.T) {
	mgr, _, link, _ := agentSession(t)
	if err := sshagent.Point(link, "/tmp/ssh-X/agent.1"); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(filepath.Dir(link), "agent-gone1234.sock")
	if err := sshagent.Point(stale, "/tmp/ssh-Y/agent.2"); err != nil {
		t.Fatal(err)
	}
	mgr.sweepAgentLinks()
	if _, err := os.Lstat(stale); err == nil {
		t.Error("the stale link survived the sweep")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("the live session's link was swept: %v", err)
	}
}

// fnoxVar is the forward these tests use, the one the feature was built for.
const fnoxVar = "FNOX_FORWARD_SOCK"

// attachWithForward attaches a client that forwards socket under fnoxVar, the way Service.Attach does.
func attachWithForward(t *testing.T, sess *Session, pid int32, socket string) attachment {
	t.Helper()
	tok := sess.reserveClient()
	sess.noteClientIdentity(tok, "v1", pid, capability.Set{})
	sess.noteClientSockets(tok, "", map[string]string{fnoxVar: socket})
	att, err := sess.attach(nil, tok)
	if err != nil {
		t.Fatalf("attach() error = %v", err)
	}
	return att
}

// A forward follows the driver as the agent does, through a link the session gets on the first client
// offering it. A client leaving takes its socket file with it, since sshd leaves that behind and a host
// with StreamLocalBindUnlink no would otherwise collect one per attach.
func TestSessionForwardFollowsTheDriver(t *testing.T) {
	mgr, sess, _, tick := agentSession(t)
	dir := shortTempDir(t)
	laptop, dune := fakeAgent(t, dir, "laptop"), fakeAgent(t, dir, "dune")
	link := mgr.dirs.ForwardSocket(sess.id, fnoxVar)

	first := attachWithForward(t, sess, 1001, laptop)
	if got := sess.linkPath(fnoxVar); got != link {
		t.Fatalf("linkPath() = %q, want %q", got, link)
	}
	if got := agentReached(link); got != "laptop" {
		t.Errorf("with one client attached, the forward reached %q, want laptop", got)
	}

	second := attachWithForward(t, sess, 1002, dune)
	if got := agentReached(link); got != "dune" {
		t.Errorf("after a second client attached, the forward reached %q, want dune", got)
	}

	tick()
	sess.noteClientInput(first.token)
	if got := agentReached(link); got != "laptop" {
		t.Errorf("after the first client typed, the forward reached %q, want laptop", got)
	}

	sess.detach(first)
	if got := agentReached(link); got != "dune" {
		t.Errorf("after the driver detached, the forward reached %q, want dune", got)
	}
	if _, err := os.Lstat(laptop); err == nil {
		t.Error("the departed client's forwarded socket was left behind")
	}

	sess.detach(second)
	if got := agentReached(link); got != "none" {
		t.Errorf("with nobody attached, the forward reached %q, want none", got)
	}
	if _, err := os.Lstat(dune); err == nil {
		t.Error("the last client's forwarded socket was left behind")
	}
}

// Only a socket of this user's at an absolute path, under a variable name that is not the agent's, is
// followed. The rest is what a failed bind or a squatter in a shared /tmp leaves at the path.
func TestUsableForwards(t *testing.T) {
	dir := shortTempDir(t)
	sock := fakeAgent(t, dir, "fnox")
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := usableForwards(slog.New(slog.DiscardHandler), map[string]string{
		fnoxVar:            sock,
		"PLAIN_FILE":       file,
		"MISSING":          filepath.Join(dir, "missing"),
		"RELATIVE":         "fnox",
		"NOT-A-NAME":       sock,
		sshagent.EnvVar:    sock,
		"GPG_AGENT_EXTRA_": sock,
	})
	want := map[string]string{fnoxVar: sock, "GPG_AGENT_EXTRA_": sock}
	if !maps.Equal(got, want) {
		t.Errorf("usableForwards() = %v, want %v", got, want)
	}
}

// A session created by a client that forwards a socket is born with the variable naming its link, pointed
// before the shell starts. A variable the environment already sets is left alone, and nothing is set for
// a forward the client does not offer.
func TestPrepareForwards(t *testing.T) {
	mgr, _, dirs := newTestManager(t, nil)
	fnox := fakeAgent(t, shortTempDir(t), "fnox")

	opts := OpenOptions{
		id:       "remote1",
		Env:      []string{"TERM=xterm-kitty", "OWN_SOCK=/tmp/own"},
		Forwards: map[string]string{fnoxVar: fnox, "OWN_SOCK": fnox},
	}
	got := mgr.prepareForwards(&opts)
	link := dirs.ForwardSocket("remote1", fnoxVar)
	if want := map[string]string{fnoxVar: link}; !maps.Equal(got, want) {
		t.Errorf("prepareForwards() = %v, want %v", got, want)
	}
	if want := []string{"TERM=xterm-kitty", "OWN_SOCK=/tmp/own", fnoxVar + "=" + link}; !slices.Equal(opts.Env, want) {
		t.Errorf("Env = %q, want %q", opts.Env, want)
	}
	if got := agentReached(link); got != "fnox" {
		t.Errorf("before the shell started, the link reached %q, want fnox", got)
	}

	bare := OpenOptions{id: "remote2", Env: []string{"TERM=xterm-kitty"}}
	if got := mgr.prepareForwards(&bare); got != nil {
		t.Errorf("prepareForwards() with no forwards = %v, want none", got)
	}
	if want := []string{"TERM=xterm-kitty"}; !slices.Equal(bare.Env, want) {
		t.Errorf("Env = %q, want %q", bare.Env, want)
	}
}

// What a remote client records names the session's link for each forward it offers, and leaves out one it
// does not, so a shell refreshing from it does not keep a variable that leads nowhere.
func TestAgentEnvNamesForwardLinks(t *testing.T) {
	mgr, sess, agentLink, _ := agentSession(t)
	fnox := fakeAgent(t, shortTempDir(t), "fnox")
	attachWithForward(t, sess, 1001, fnox)

	got := sess.agentEnv(map[string]string{"TERM": "xterm-kitty"}, map[string]string{fnoxVar: fnox})
	want := map[string]string{
		"TERM":          "xterm-kitty",
		sshagent.EnvVar: agentLink,
		fnoxVar:         mgr.dirs.ForwardSocket(sess.id, fnoxVar),
	}
	if !maps.Equal(got, want) {
		t.Errorf("agentEnv() with the forward = %v, want %v", got, want)
	}

	got = sess.agentEnv(map[string]string{"TERM": "xterm-kitty"}, nil)
	want = map[string]string{"TERM": "xterm-kitty", sshagent.EnvVar: agentLink}
	if !maps.Equal(got, want) {
		t.Errorf("agentEnv() without it = %v, want %v", got, want)
	}
}

// A forward link a stopped server left for a session nobody holds is swept with the agent links.
func TestReconcileSweepsForwardLinks(t *testing.T) {
	mgr, sess, _, _ := agentSession(t)
	live := mgr.dirs.ForwardSocket(sess.id, fnoxVar)
	stale := mgr.dirs.ForwardSocket("gone1234", fnoxVar)
	for _, link := range []string{live, stale} {
		if err := sshagent.Point(link, "/tmp/cm-fwd-x.sock"); err != nil {
			t.Fatal(err)
		}
	}
	mgr.sweepAgentLinks()
	if _, err := os.Lstat(stale); err == nil {
		t.Error("the stale link survived the sweep")
	}
	if _, err := os.Lstat(live); err != nil {
		t.Errorf("the live session's link was swept: %v", err)
	}
}
