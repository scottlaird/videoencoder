//go:build !unix

package ffmpeg

import "os"

func peakRSS(*os.ProcessState) int64 { return 0 }
