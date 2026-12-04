package ffmpeg

import (
	"context"
	"os"
	"time"
)

// Usage is what a finished command used.
type Usage struct {
	CPU     time.Duration // user plus system time
	PeakRSS int64         // bytes; 0 if unknown
}

type usageKey struct{}

// WithUsage returns a context in which commands run by ExecRunner
// report what they used to f when they exit, successfully or not.
func WithUsage(ctx context.Context, f func(Usage)) context.Context {
	return context.WithValue(ctx, usageKey{}, f)
}

// ReportUsage sends u to ctx's WithUsage function, if it has one: for
// runners that don't run a subprocess, such as fakes in tests.
func ReportUsage(ctx context.Context, u Usage) {
	if f, ok := ctx.Value(usageKey{}).(func(Usage)); ok {
		f(u)
	}
}

// reportProcess reports what the exited process ps used.
func reportProcess(ctx context.Context, ps *os.ProcessState) {
	if ps == nil {
		return
	}
	u := Usage{CPU: ps.UserTime() + ps.SystemTime(), PeakRSS: peakRSS(ps)}
	ReportUsage(ctx, u)
}
