package clone

import (
	"os"

	"golang.org/x/sys/unix"
)

func reflink(src *os.File, dst string) (bool, error) {
	if err := unix.Fclonefileat(int(src.Fd()), unix.AT_FDCWD, dst, 0); err != nil {
		if unsupported(err) {
			return false, nil
		}
		return false, &os.PathError{Op: "clonefile", Path: src.Name(), Err: err}
	}
	// A clone inherits the mode and flags of the original.
	if err := unix.Chmod(dst, 0o600); err != nil {
		if ferr := unix.Chflags(dst, 0); ferr != nil {
			return false, ferr
		}
		if err := unix.Chmod(dst, 0o600); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Flush writes staged files to disk before they replace anything.
func Flush(dir int, names []string) error {
	for _, n := range names {
		fd, err := unix.Openat(dir, n, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		err = unix.Fsync(fd)
		unix.Close(fd)
		if err != nil {
			return err
		}
	}
	return nil
}
