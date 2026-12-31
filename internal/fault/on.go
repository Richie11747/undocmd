//go:build undocmdtest

package fault

import (
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var seen = map[string]int{}

// UNDOCMD_SLOW is "point:duration" and delays every pass through that point.
func slow(point string) {
	name, d, _ := strings.Cut(os.Getenv("UNDOCMD_SLOW"), ":")
	if name == point {
		if wait, err := time.ParseDuration(d); err == nil {
			time.Sleep(wait)
		}
	}
}

// At kills the process with SIGKILL when UNDOCMD_FAULT is "point:n" and point
// is reached for the nth time.
func At(point string) {
	slow(point)
	name, n, _ := strings.Cut(os.Getenv("UNDOCMD_FAULT"), ":")
	if name != point {
		return
	}
	seen[point]++
	if want, _ := strconv.Atoi(n); want == seen[point] {
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
		time.Sleep(time.Hour)
	}
}
