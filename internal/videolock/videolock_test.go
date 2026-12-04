package videolock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireRelease(t *testing.T) {
	path := Path(t.TempDir(), "foo")
	l, err := Acquire(path, "render")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Acquire(path, "tune")
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("second Acquire() = %v, want a *HeldError", err)
	}
	if got, want := held.Holder.Purpose, "render"; got != want {
		t.Errorf("holder purpose = %q, want %q", got, want)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file after Release: %v, want it gone", err)
	}
	l2, err := Acquire(path, "tune")
	if err != nil {
		t.Fatalf("Acquire() after Release = %v", err)
	}
	l2.Release()
}

func TestTakeOver(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		age      time.Duration
		alive    bool
		takeOver bool
	}{
		{"fresh, alive here", "", time.Second, true, false},
		{"fresh, dead here", "", time.Second, false, true},
		{"fresh, elsewhere", "otherhost", time.Second, false, false},
		{"stale, elsewhere", "otherhost", Stale + time.Second, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.lock")
			host := tt.host
			if host == "" {
				host, _ = os.Hostname()
			}
			data := `{"host":"` + host + `","pid":999999,"purpose":"render","owner":"old"}`
			if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
			then := time.Now().Add(-tt.age)
			if err := os.Chtimes(path, then, then); err != nil {
				t.Fatal(err)
			}
			defer func(f func(int) bool) { alive = f }(alive)
			alive = func(int) bool { return tt.alive }

			l, err := Acquire(path, "tune")
			if got := err == nil; got != tt.takeOver {
				t.Fatalf("Acquire() = %v; took over %v, want %v", err, got, tt.takeOver)
			}
			if l != nil {
				if err := l.Release(); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestReleaseAfterTakeOver(t *testing.T) {
	path := Path(t.TempDir(), "foo")
	l, err := Acquire(path, "render")
	if err != nil {
		t.Fatal(err)
	}
	// Someone decided it was abandoned and replaced it.
	if err := os.WriteFile(path, []byte(`{"host":"other","pid":1,"owner":"new"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err == nil {
		t.Error("Release() = nil, want an error about the takeover")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("Release() removed the new holder's lock: %v", err)
	}
}
