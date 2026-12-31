package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/scottlaird/videoencoder/internal/cluster/api"
)

// A recheck that finds a new encoder while a hello is in flight, after
// the hello listed the old ones, gets a second hello, and only one.
func TestRecheckDuringHello(t *testing.T) {
	w := &Worker{
		Caps:    api.Caps{Encoders: []string{"libx264"}, Budget: api.Resources{Threads: 8, MemoryGB: 8}},
		rehello: make(chan struct{}, 1),
		changed: make(chan struct{}),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var mu sync.Mutex
	var hellos [][]string // the encoders in each hello
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+api.PathHello, func(rw http.ResponseWriter, r *http.Request) {
		var h api.Hello
		if err := json.NewDecoder(r.Body).Decode(&h); err != nil {
			t.Errorf("decoding hello: %v", err)
		}
		mu.Lock()
		hellos = append(hellos, h.Caps.Encoders)
		first := len(hellos) == 1
		mu.Unlock()
		if first {
			w.applyRecheck([]string{"hevc_qsv", "libx264"}, nil)
		}
		api.WriteJSON(rw, http.StatusOK, api.HelloReply{})
	})
	mux.HandleFunc("POST "+api.PathLease, func(rw http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		second := len(hellos) == 2
		mu.Unlock()
		if second {
			cancel() // the worker is polling again: done
		}
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	w.Client = api.NewClient(base, nil)

	// The first hello answers a request made before it.
	w.askRehello()
	if err := w.session(ctx); !errors.Is(err, errRehello) {
		t.Fatalf("first session = %v, want %v", err, errRehello)
	}
	if err := w.session(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("second session = %v, want %v", err, context.Canceled)
	}
	mu.Lock()
	defer mu.Unlock()
	want := [][]string{{"libx264"}, {"hevc_qsv", "libx264"}}
	if !slices.EqualFunc(hellos, want, slices.Equal) {
		t.Errorf("encoders in hellos = %v, want %v", hellos, want)
	}
	if n := len(w.rehello); n != 0 {
		t.Errorf("%d hellos still asked for, want 0", n)
	}
}
