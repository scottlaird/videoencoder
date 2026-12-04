//go:build unix

package ffmpeg

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

// peakRSS is ps's maximum resident set size in bytes. getrusage
// reports it in bytes on macOS and in kilobytes elsewhere.
func peakRSS(ps *os.ProcessState) int64 {
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "ios" {
		return int64(ru.Maxrss)
	}
	return int64(ru.Maxrss) * 1024
}

// stopGently makes cmd's context cancellation send SIGTERM, so ffmpeg
// can stop cleanly, and SIGKILL only if it's still running 10 seconds
// later.
func stopGently(cmd *exec.Cmd) {
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
}
