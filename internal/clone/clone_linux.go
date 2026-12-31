package clone

import (
	"os"

	"golang.org/x/sys/unix"
)

func reflink(src *os.File, dst string) (bool, error) {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	err = unix.IoctlFileClone(int(out.Fd()), int(src.Fd()))
	cerr := out.Close()
	if err == nil && cerr == nil {
		return true, nil
	}
	os.Remove(dst)
	if err == nil {
		return false, cerr
	}
	if unsupported(err) {
		return false, nil
	}
	return false, &os.PathError{Op: "clone", Path: src.Name(), Err: err}
}

// Flush writes staged files to disk before they replace anything.
func Flush(dir int, _ []string) error { return unix.Syncfs(dir) }
