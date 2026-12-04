package server

import (
	"fmt"
	"os"
	"strings"
)

// groupsOf reports a process's supplementary groups from the Groups line of /proc/PID/status. ok is false
// when the process is gone or /proc does not say.
func groupsOf(pid int) (gids []string, ok bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return nil, false
	}
	for line := range strings.Lines(string(b)) {
		if rest, found := strings.CutPrefix(line, "Groups:"); found {
			return strings.Fields(rest), true
		}
	}
	return nil, false
}
