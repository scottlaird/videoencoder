package publish

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinkOrCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.mp4")
	if err := os.WriteFile(src, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out", "b.mov")
	if err := LinkOrCopy(src, dst); err != nil {
		t.Fatalf("LinkOrCopy() = %v", err)
	}
	st, _ := os.Stat(src)
	dt, err := os.Stat(dst)
	if err != nil || !os.SameFile(st, dt) {
		t.Errorf("dst isn't a hard link to src: %v", err)
	}
	// Again is a no-op, and a new src replaces dst.
	if err := LinkOrCopy(src, dst); err != nil {
		t.Fatal(err)
	}
	src2 := filepath.Join(dir, "c.mp4")
	if err := os.WriteFile(src2, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := LinkOrCopy(src2, dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "two" {
		t.Errorf("dst = %q, want two", got)
	}
	if got, _ := os.ReadFile(src); string(got) != "one" {
		t.Errorf("replacing dst changed the old src: %q", got)
	}
	if _, err := os.Stat(dst + ".partial"); err == nil {
		t.Error("left a .partial behind")
	}
}
