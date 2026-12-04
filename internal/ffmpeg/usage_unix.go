//go:build unix

package ffmpeg

import (
	"os"
	"runtime"
	"syscall"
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
