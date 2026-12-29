package master

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
	"github.com/scottlaird/videoencoder/internal/cluster/pki"
	"github.com/scottlaird/videoencoder/internal/progress"
)

// goalCluster is a test cluster whose master runs goals with exec,
// keeping them in a directory of its own.
func goalCluster(t *testing.T, exec GoalExec) (*testCluster, *api.Client, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "goals")
	ctx, cancel := context.WithCancel(context.Background())
	c := newTestCluster(t, func(m *Master) {
		m.Exec = exec
		m.Check = func(req api.GoalRequest) error {
			if strings.Contains(req.Targets[0], "bad") {
				return errors.New("no such video")
			}
			return nil
		}
		if err := m.LoadGoals(ctx, dir, false); err != nil {
			t.Fatal(err)
		}
	})
	t.Cleanup(cancel)
	own := c.issue(pki.Identity{Role: pki.RoleClient, Name: "studio"})
	return c, c.client(own), dir
}

func readGoalFile(t *testing.T, dir, id string) api.Goal {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, id+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var g api.Goal
	if err := yaml.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

// events reads a goal's event stream to its end.
func events(t *testing.T, cl *api.Client, id string) ([]api.Event, *api.Goal) {
	t.Helper()
	var evs []api.Event
	var final *api.Goal
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := cl.Stream(ctx, api.PathGoals+"/"+id+"/events", func(data []byte) error {
		var ev api.Event
		if err := json.Unmarshal(data, &ev); err != nil {
			return err
		}
		if ev.Goal != nil {
			final = ev.Goal
		} else {
			evs = append(evs, ev)
		}
		return nil
	})
	if err != nil && final == nil {
		t.Fatalf("streaming events: %v", err)
	}
	return evs, final
}

// A watcher who joins late hears when a task moved to a worker, though
// not each update since.
func TestGoalReplaysWorkerChanges(t *testing.T) {
	_, cl, dir := goalCluster(t, func(ctx context.Context, g api.Goal) error {
		for _, st := range []progress.State{
			{Waiting: true}, {Text: "0%", Worker: "render1"}, {Text: "10%", Worker: "render1"},
			{Text: "10%", Worker: "render1", Stalled: true}, {Waiting: true}, {Text: "0%", Worker: "render2"}, {Text: "90%", Worker: "render2"},
		} {
			progress.UpdateBatchTask(ctx, "foo", "hd", "hd", st, "")
		}
		return nil
	})
	var g api.Goal
	if _, err := cl.Do(context.Background(), http.MethodPost, api.PathGoals, api.GoalRequest{Targets: []string{"webvideo:foo"}}, &g); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the goal to end", func() bool { return readGoalFile(t, dir, g.ID).State == api.GoalDone })
	evs, _ := events(t, cl, g.ID)
	var got []string
	for _, ev := range evs {
		got = append(got, strings.TrimSpace(ev.State.Worker+" "+ev.State.Text))
	}
	want := []string{"render1 0%", "render1 10%", "", "render2 0%", "render2 90%"}
	if !slices.Equal(got, want) {
		t.Errorf("replayed %q, want %q", got, want)
	}
}

func TestGoalRuns(t *testing.T) {
	release := make(chan struct{})
	var got api.Goal
	c, cl, dir := goalCluster(t, func(ctx context.Context, g api.Goal) error {
		got = g
		progress.StartVideo(ctx, "foo")
		progress.StartTask(ctx, "foo", "main/h264-1080", "")
		progress.UpdateTask(ctx, "foo", "main/h264-1080", "10%")
		progress.UpdateTask(ctx, "foo", "main/h264-1080", "50%")
		<-release
		progress.FinishTask(ctx, "foo", "main/h264-1080", "", nil)
		progress.FinishVideo(ctx, "foo", nil)
		return nil
	})
	ctx := context.Background()
	req := api.GoalRequest{Targets: []string{"webvideo:2026/foo"}, Rebuild: "*", Overrides: map[string]any{"publish": map[string]any{"to": []any{"s3"}}}}
	var g api.Goal
	if _, err := cl.Do(ctx, http.MethodPost, api.PathGoals, req, &g); err != nil {
		t.Fatal(err)
	}
	if g.State != api.GoalLive || g.By != "client/studio" {
		t.Errorf("submitted goal = %+v", g)
	}
	if f := readGoalFile(t, dir, g.ID); f.State != api.GoalLive || f.Targets[0] != "webvideo:2026/foo" {
		t.Errorf("goal file = %+v", f)
	}

	// A watcher that joins midway sees what happened so far, with only
	// the latest update.
	waitFor(t, "the goal to start", func() bool {
		return len(c.m.Goals()) == 1 && c.m.Goals()[0].Current == "foo"
	})
	var mu sync.Mutex
	var live []api.Event
	streamed := make(chan *api.Goal, 1)
	go func() {
		var final *api.Goal
		cl.Stream(ctx, api.PathGoals+"/"+g.ID+"/events", func(data []byte) error {
			var ev api.Event
			json.Unmarshal(data, &ev)
			if ev.Goal != nil {
				final = ev.Goal
				return errors.New("done")
			}
			mu.Lock()
			live = append(live, ev)
			mu.Unlock()
			return nil
		})
		streamed <- final
	}()
	waitFor(t, "the replay", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(live) >= 3
	})
	close(release)
	final := <-streamed
	if final == nil || final.State != api.GoalDone {
		t.Fatalf("final event = %+v", final)
	}
	mu.Lock()
	var updates []string
	for _, ev := range live {
		if ev.Kind == progress.TaskUpdated {
			updates = append(updates, ev.Detail)
		}
	}
	mu.Unlock()
	if len(updates) != 1 || updates[0] != "50%" {
		t.Errorf("replayed updates = %v, want only the latest", updates)
	}
	if got.Rebuild != "*" || got.Targets[0] != "webvideo:2026/foo" {
		t.Errorf("exec got %+v", got)
	}

	// Afterwards: the file, the status, and a replay that ends with the
	// goal.
	if f := readGoalFile(t, dir, g.ID); f.State != api.GoalDone || f.Ended.IsZero() {
		t.Errorf("goal file after = %+v", f)
	}
	var st api.GoalStatus
	if _, err := cl.Do(ctx, http.MethodGet, api.PathGoals+"/"+g.ID, nil, &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Videos) != 1 || st.Videos[0].Status != "done" || st.Videos[0].Tasks[0].Status != "done" {
		t.Errorf("status = %+v", st)
	}
	evs, end := events(t, cl, g.ID)
	if end == nil || end.State != api.GoalDone || len(evs) < 4 {
		t.Errorf("replay of a finished goal = %d events, end %+v", len(evs), end)
	}
}

func TestGoalRefused(t *testing.T) {
	_, cl, _ := goalCluster(t, func(ctx context.Context, g api.Goal) error { return nil })
	var e *api.Error
	_, err := cl.Do(context.Background(), http.MethodPost, api.PathGoals, api.GoalRequest{Targets: []string{"webvideo:bad"}}, nil)
	if !errors.As(err, &e) || e.Status != http.StatusBadRequest || !strings.Contains(e.Message, "no such video") {
		t.Errorf("submitting a bad goal = %v, want 400", err)
	}
	_, err = cl.Do(context.Background(), http.MethodPost, api.PathGoals, api.GoalRequest{}, nil)
	if !errors.As(err, &e) || e.Status != http.StatusBadRequest {
		t.Errorf("submitting no targets = %v, want 400", err)
	}
}

func TestGoalFailsAndCancels(t *testing.T) {
	c, cl, dir := goalCluster(t, func(ctx context.Context, g api.Goal) error {
		if g.Targets[0] == "webvideo:fails" {
			return errors.New("encoding failed")
		}
		<-ctx.Done()
		return ctx.Err()
	})
	ctx := context.Background()
	var failing, slow api.Goal
	cl.Do(ctx, http.MethodPost, api.PathGoals, api.GoalRequest{Targets: []string{"webvideo:fails"}}, &failing)
	cl.Do(ctx, http.MethodPost, api.PathGoals, api.GoalRequest{Targets: []string{"webvideo:slow"}}, &slow)
	_, end := events(t, cl, failing.ID)
	if end == nil || end.State != api.GoalFailed || end.Error != "encoding failed" {
		t.Errorf("failed goal ended %+v", end)
	}
	var g api.Goal
	if _, err := cl.Do(ctx, http.MethodPost, api.PathGoals+"/"+slow.ID+"/cancel", nil, &g); err != nil || g.State != api.GoalCancelled {
		t.Errorf("cancel = %+v, %v", g, err)
	}
	if f := readGoalFile(t, dir, slow.ID); f.State != api.GoalCancelled {
		t.Errorf("cancelled goal's file = %+v", f)
	}
	var live []api.GoalSummary
	if _, err := cl.Do(ctx, http.MethodGet, api.PathGoals+"?state=live", nil, &live); err != nil || len(live) != 0 {
		t.Errorf("live goals = %+v, %v", live, err)
	}
	if len(c.m.Goals()) != 2 {
		t.Errorf("Goals() = %+v", c.m.Goals())
	}
}

// A goal still live when the master stops resumes when one starts.
func TestGoalResumes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "goals")
	ctx1, stop1 := context.WithCancel(context.Background())
	started := make(chan struct{}, 1)
	c1 := newTestCluster(t, func(m *Master) {
		m.Exec = func(ctx context.Context, g api.Goal) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}
		if err := m.LoadGoals(ctx1, dir, false); err != nil {
			t.Fatal(err)
		}
	})
	own := c1.issue(pki.Identity{Role: pki.RoleClient, Name: "studio"})
	var g api.Goal
	if _, err := c1.client(own).Do(context.Background(), http.MethodPost, api.PathGoals, api.GoalRequest{Targets: []string{"webvideo:x"}}, &g); err != nil {
		t.Fatal(err)
	}
	<-started

	// While the first master holds the lock, another can't start.
	ctx2, stop2 := context.WithCancel(context.Background())
	defer stop2()
	other := New(c1.ca, c1.reg, nil, "test")
	other.Exec = func(ctx context.Context, g api.Goal) error { return nil }
	if err := other.LoadGoals(ctx2, dir, false); err == nil || !strings.Contains(err.Error(), "another master") {
		t.Errorf("second master's LoadGoals = %v, want refused", err)
	}

	stop1()
	waitFor(t, "the lock to go", func() bool {
		_, err := os.Stat(filepath.Join(dir, "master.lock"))
		return os.IsNotExist(err)
	})
	if f := readGoalFile(t, dir, g.ID); f.State != api.GoalLive {
		t.Fatalf("goal after the master stopped = %+v, want still live", f)
	}
	resumed := make(chan string, 1)
	other.Exec = func(ctx context.Context, g api.Goal) error {
		resumed <- g.ID
		return nil
	}
	if err := other.LoadGoals(ctx2, dir, false); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-resumed:
		if id != g.ID {
			t.Errorf("resumed %s, want %s", id, g.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the goal didn't resume")
	}
	waitFor(t, "the resumed goal to finish", func() bool {
		return readGoalFile(t, dir, g.ID).State == api.GoalDone
	})
}
