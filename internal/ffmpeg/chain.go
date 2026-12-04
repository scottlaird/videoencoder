package ffmpeg

import (
	"context"
	"os"
	"time"
)

// Chain is ffmpeg commands that run one after another on one machine,
// as a unit: a tune trial's encode and then its scoring, say. A
// cluster runs a chain as one task on one worker, so files that pass
// from one command to the next never cross the network.
type Chain struct {
	// Label names the chain for people.
	Label string
	// Cmds are the commands, each a full argv with "ffmpeg" first. Each
	// runs once the one before it has succeeded.
	Cmds [][]string
	// Scratch, if set, is a directory private to the chain, for files
	// only its own commands use: made before the first command and
	// removed after the last. A cluster puts it on the worker's own
	// disk.
	Scratch string
	// Outputs are the files the chain leaves behind, outside Scratch. A
	// cluster has each attempt write its own copies and moves the
	// winner's into place, so they appear whole or not at all.
	Outputs []string
	// Sizes are files, in Scratch or not, whose sizes RunChain returns,
	// measured after the last command.
	Sizes []string
	// Pin, if set, is the class of device its hardware encoder must use,
	// such as "qsv/A310"; see Job.Pin.
	Pin string
	// Total is the first command's input duration, for progress.
	Total time.Duration
	// Progress, if set, is told which command is running, counting from
	// 0, and how far the first has got.
	Progress func(step int, p Progress)
}

// A ChainRunner runs chains, returning the sizes of their Sizes.
type ChainRunner interface {
	RunChain(ctx context.Context, c *Chain) ([]int64, error)
}

// LocalChains runs chains on this machine, with Runner.
type LocalChains struct {
	Runner Runner
}

func (l LocalChains) RunChain(ctx context.Context, c *Chain) ([]int64, error) {
	if c.Scratch != "" {
		if err := os.MkdirAll(c.Scratch, 0o755); err != nil {
			return nil, err
		}
		defer os.RemoveAll(c.Scratch)
	}
	for i, argv := range c.Cmds {
		var err error
		pr, ok := l.Runner.(ProgressRunner)
		switch {
		case ok && c.Progress != nil && i == 0:
			err = pr.RunProgress(ctx, argv, c.Total, func(p Progress) { c.Progress(0, p) })
		default:
			if c.Progress != nil {
				c.Progress(i, Progress{Total: c.Total, Encoded: c.Total})
			}
			err = l.Runner.Run(ctx, argv)
		}
		if err != nil {
			return nil, err
		}
	}
	sizes := make([]int64, len(c.Sizes))
	for i, p := range c.Sizes {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		sizes[i] = st.Size()
	}
	return sizes, nil
}
