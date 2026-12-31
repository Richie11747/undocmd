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

// File copies the open file src to the new file dst (mode 0600) and reports
// whether copy-on-write was used. dst must not exist.
func File(src *os.File, dst string) (cow bool, err error) {
	if cow, err := reflink(src, dst); cow || err != nil {
		return cow, err
	}
	return false, Copy(src, dst)
}

// Copy always copies the bytes.
func Copy(src *os.File, dst string) (err error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(dst)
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

// Works reports whether copy-on-write works between src and dst. It leaves dst
// behind on success.
func Works(src *os.File, dst string) bool {
	cow, err := reflink(src, dst)
	return err == nil && cow
}
