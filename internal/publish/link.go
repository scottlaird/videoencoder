package publish

import (
	"io"
	"os"
	"path/filepath"
)

// LinkOrCopy puts the file at src at dst, replacing what's there
// atomically: as a hard link where it can, or else, as across
// filesystems, as a copy. dst's directory is made if need be. A dst
// that is already src is left alone.
func LinkOrCopy(src, dst string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if dt, err := os.Stat(dst); err == nil && os.SameFile(st, dt) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".partial"
	os.Remove(tmp)
	if err := os.Link(src, tmp); err != nil {
		if err := copyFile(src, tmp); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
