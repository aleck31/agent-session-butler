package agent

import (
	"time"

	"golang.org/x/sys/unix"
)

// pidStarted returns when a running process started.
func pidStarted(pid int) (time.Time, bool) {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(p.Proc.P_starttime.Unix()), true
}
