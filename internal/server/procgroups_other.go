//go:build !linux

package server

// groupsOf reports that another process's groups cannot be read here, so checkStaleLogin stays quiet.
//
// darwin has no /proc, and reading them through sysctl's kinfo_proc gives at most 16 groups, which reads as
// a process missing whatever came after. A diagnostic that invents a difference is worse than one that says
// nothing.
func groupsOf(pid int) (gids []string, ok bool) {
	return nil, false
}
