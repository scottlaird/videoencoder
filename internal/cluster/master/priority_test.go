package master

import (
	"context"
	"slices"
	"testing"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// Tasks queue behind every task of their priority or higher, and a
// requeued one goes to the front of its priority's.
func TestQueuePriority(t *testing.T) {
	c := newTestCluster(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, q := range []struct {
		label    string
		priority int
	}{{"a", 0}, {"b", -1}, {"c", 0}, {"d", 1}, {"e", -1}} {
		go c.m.RunTask(WithPriority(ctx, q.priority), q.label, api.Task{Tool: "ffmpeg", Args: []string{q.label}}, nil)
		waitFor(t, "task "+q.label+" to queue", func() bool {
			c.m.mu.Lock()
			defer c.m.mu.Unlock()
			return slices.ContainsFunc(c.m.queue, func(t *task) bool { return t.label == q.label })
		})
	}
	labels := func() []string {
		c.m.mu.Lock()
		defer c.m.mu.Unlock()
		var out []string
		for _, t := range c.m.queue {
			out = append(out, t.label)
		}
		return out
	}
	if got, want := labels(), []string{"d", "a", "c", "b", "e"}; !slices.Equal(got, want) {
		t.Errorf("queue = %v, want %v", got, want)
	}
	c.m.mu.Lock()
	i := slices.IndexFunc(c.m.queue, func(t *task) bool { return t.label == "e" })
	e := c.m.queue[i]
	c.m.queue = slices.Delete(c.m.queue, i, i+1)
	c.m.requeueLocked(e)
	c.m.mu.Unlock()
	if got, want := labels(), []string{"d", "a", "c", "e", "b"}; !slices.Equal(got, want) {
		t.Errorf("after requeueing e, queue = %v, want %v", got, want)
	}
}
