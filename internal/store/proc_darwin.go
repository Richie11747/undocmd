package store

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// ProcStart returns a value that tells apart two processes that got the same
// PID. It is empty when the process does not exist.
func ProcStart(pid int) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	const zombie = 5 // SZOMB
	if err != nil || int(kp.Proc.P_pid) != pid || kp.Proc.P_stat == zombie {
		return ""
	}
	return strconv.FormatInt(kp.Proc.P_starttime.Nano(), 10)
}
