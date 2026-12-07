package progress

import (
	"slices"
	"strconv"
	"strings"
)

// Group is tasks a list shows together: the outputs of one ffmpeg
// command (Batch set), or a single task.
type Group struct {
	Tasks []Task // in the order they were reported
	Batch bool
}

// Names lists g's tasks: "hdr/av1-480, hdr/av1-720".
func (g Group) Names() string {
	names := make([]string, len(g.Tasks))
	for i, t := range g.Tasks {
		names[i] = t.Name
	}
	return strings.Join(names, ", ")
}

// Heading says how a batch is doing, for the line above its Names:
// "running on render2 · 45% · 6:10, about 7:32 left", "waiting for a
// worker · settings changed", or "queued · new". Pending batches give
// their tasks' reasons for being rebuilt.
func (g Group) Heading() string {
	t := g.Tasks[0]
	var reasons []string
	for _, t := range g.Tasks {
		if t.Detail != "" && !slices.Contains(reasons, t.Detail) {
			reasons = append(reasons, t.Detail)
		}
	}
	why := strings.Join(reasons, ", ")
	switch {
	case t.State.Waiting:
		return join("waiting for a worker", why)
	case t.Status == Queued:
		return join("queued", why)
	case t.State.Text != "":
		return "running " + t.State.Text
	}
	return join("running", why)
}

// Arrange groups tasks for a list, the outputs of each ffmpeg command
// together, and orders the groups: running ones first, the one with the
// most time left at the top and those that don't know yet at the
// bottom; then pending ones; then finished ones. Otherwise the order is
// as reported. Only running and pending tasks are grouped by batch;
// finished ones are each a group of their own.
func Arrange(tasks []Task) []Group {
	const (
		running = iota
		pending
		finished
	)
	category := func(t Task) int {
		switch {
		case t.Pending():
			return pending
		case t.Status == Running:
			return running
		}
		return finished
	}
	type group struct {
		cat int
		Group
	}
	var groups []*group
	byKey := map[string]*group{}
	for i, t := range tasks {
		cat := category(t)
		key := strconv.Itoa(cat) + "\x00"
		if t.Batch != "" && cat != finished {
			key += "b" + t.Batch
		} else {
			key += "t" + strconv.Itoa(i)
		}
		g := byKey[key]
		if g == nil {
			g = &group{cat: cat, Group: Group{Batch: t.Batch != "" && cat != finished}}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.Tasks = append(g.Tasks, t)
	}
	slices.SortStableFunc(groups, func(a, b *group) int {
		if a.cat != b.cat {
			return a.cat - b.cat
		}
		if a.cat != running {
			return 0
		}
		ra, rb := a.Tasks[0].State.Remaining, b.Tasks[0].State.Remaining
		switch {
		case ra == rb:
			return 0
		case ra == 0:
			return 1
		case rb == 0:
			return -1
		case ra > rb:
			return -1
		}
		return 1
	})
	out := make([]Group, len(groups))
	for i, g := range groups {
		out[i] = g.Group
	}
	return out
}

// join joins the non-empty parts with " · ".
func join(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}
