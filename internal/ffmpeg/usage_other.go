//go:build !unix

package ffmpeg

import (
	"os"
	"os/exec"
)

func peakRSS(*os.ProcessState) int64 { return 0 }

func stopGently(*exec.Cmd) {}
