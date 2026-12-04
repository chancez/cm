package server

import (
	"reflect"
	"testing"
)

// The case that prompted the check: docker added to the user after the login the server descends from.
// The server is reported with how to replace it, a stale session with how to restart its shell, and a
// current one not at all.
func TestStaleLoginFindings(t *testing.T) {
	login := []string{"27", "988", "1001"}
	stale := []string{"27", "1001"}
	procs := []processGroups{
		{pid: 335541, gids: stale},
		{session: "work", pid: 60631, gids: stale},
		{session: "fresh", pid: 70000, gids: []string{"1001", "988", "27"}},
		// Removed from a group as well as added to one, which is the direction that matters for access.
		{session: "revoked", pid: 70001, gids: []string{"4", "27", "1001"}},
	}
	names := map[string]string{"988": "docker", "4": "adm"}
	got := staleLoginFindings(login, procs, func(gid string) string { return names[gid] })
	want := []Finding{
		{
			Kind: FindingStaleLogin,
			Detail: "the server (pid 335541) runs without docker (988), which a fresh login gets " +
				"differently, and every session it starts inherits that; restart it from a fresh login " +
				"with `cm --remote HOST server restart` from the client machine, or `cm server restart` " +
				"in a new ssh login here",
		},
		{
			Kind: FindingStaleLogin, Session: "work", ShellPID: 60631,
			Detail: "this session's shell (pid 60631) runs without docker (988), and a running process " +
				"keeps the groups it started with; once the server is current, `cm shelve work` then " +
				"`cm restore work` starts a new shell for a persisted session, and any other needs replacing",
		},
		{
			Kind: FindingStaleLogin, Session: "revoked", ShellPID: 70001,
			Detail: "this session's shell (pid 70001) runs without docker (988) and still with adm (4), and " +
				"a running process keeps the groups it started with; once the server is current, " +
				"`cm shelve revoked` then `cm restore revoked` starts a new shell for a persisted session, " +
				"and any other needs replacing",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("staleLoginFindings() =\n%+v\nwant\n%+v", got, want)
	}
}

// A gid with no name is shown as the number alone, rather than as an empty name.
func TestGroupListUnnamed(t *testing.T) {
	if got, want := groupList([]string{"988", "4"}, func(string) string { return "" }), "988, 4"; got != want {
		t.Errorf("groupList() = %q, want %q", got, want)
	}
}
