//go:build linux || darwin

// Package clone copies file contents, using copy-on-write where the
// filesystem supports it. It never creates hard links: an in-place edit of the
// original would silently change the snapshot too.
package clone

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Cwd as dir means that the name is an ordinary path.
const Cwd = unix.AT_FDCWD

// File copies the open file src to the new file name (mode 0600) in the open
// folder dir and reports whether copy-on-write was used. The file must not
// exist. Working relative to dir means that nobody can redirect the write by
// swapping the folder for a symlink.
func File(src *os.File, dir int, name string) (cow bool, err error) {
	if cow, err := reflink(src, dir, name); cow || err != nil {
		return cow, err
	}
	return false, plain(src, dir, name)
}

func create(dir int, name string) (*os.File, error) {
	const flags = unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_NOFOLLOW | unix.O_CLOEXEC
	for {
		fd, err := unix.Openat(dir, name, flags, 0o600)
		if err == nil {
			return os.NewFile(uintptr(fd), name), nil
		}
		if err != unix.EINTR {
			return nil, &os.PathError{Op: "create", Path: name, Err: err}
		}
	}
}

func plain(src *os.File, dir int, name string) (err error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	out, err := create(dir, name)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			unix.Unlinkat(dir, name, 0)
		}
	}()
	_, err = io.Copy(out, src)
	return err
}

// unsupported lists errors that mean "use a plain copy instead".
func unsupported(err error) bool {
	switch err {
	case unix.EOPNOTSUPP, unix.ENOTTY, unix.EXDEV, unix.EINVAL, unix.ENOSYS, unix.EPERM, unix.EACCES, unix.ETXTBSY:
		return true
	}
	return false
}

// Works reports whether copy-on-write works between src and the path dst. It
// leaves dst behind on success.
func Works(src *os.File, dst string) bool {
	cow, err := reflink(src, Cwd, dst)
	return err == nil && cow
}
