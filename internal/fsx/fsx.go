//go:build linux || darwin

// Package fsx gives access to files below a watched folder without ever
// following a symlink. Every path component is opened relative to its parent
// directory, so a symlink planted by a command cannot redirect a read or a
// write to somewhere outside the folder.
package fsx

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// StagePrefix names the temporary folder that undo creates inside a watched
// folder. Scans never report it.
const StagePrefix = ".undocmd-stage-"

// Kinds of filesystem objects.
const (
	File    = "file"
	Dir     = "dir"
	Link    = "link"
	Special = "special"
)

// Stat is the part of stat(2) undocmd cares about.
type Stat struct {
	Kind         string
	Mode         uint32
	Size         int64
	Mtime, Ctime int64
	Dev, Ino     uint64
}

func fromUnix(st *unix.Stat_t) Stat {
	s := Stat{
		Mode:  uint32(st.Mode) & 0o7777,
		Mtime: st.Mtim.Nano(),
		Ctime: st.Ctim.Nano(),
		Dev:   uint64(st.Dev),
		Ino:   uint64(st.Ino),
	}
	switch uint32(st.Mode) & unix.S_IFMT {
	case unix.S_IFREG:
		s.Kind, s.Size = File, st.Size
	case unix.S_IFDIR:
		s.Kind = Dir
	case unix.S_IFLNK:
		s.Kind = Link
	default:
		s.Kind = Special
	}
	return s
}

// Root is an open watched folder. All paths are relative and slash separated;
// "." is the folder itself.
type Root struct {
	Path string
	// Force lets undocmd temporarily grant the owner access to a folder or
	// file that a command made unreadable. Modes are put back on Close.
	Force bool

	fd     int
	dir    string // path of the cached directory
	dirfd  int    // cached descriptor, -1 when empty
	fixed  map[string]uint32
	device uint64
}

// OpenRoot opens a watched folder. It must still be a real folder at the exact
// path that was recorded.
func OpenRoot(p string) (*Root, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return nil, err
	}
	if real != p {
		return nil, fmt.Errorf("%s is no longer the same folder (it now leads to %s)", p, real)
	}
	fd, err := openat(unix.AT_FDCWD, p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: p, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return &Root{Path: p, fd: fd, dirfd: -1, fixed: map[string]uint32{}, device: uint64(st.Dev)}, nil
}

// Device is the filesystem the folder lives on.
func (r *Root) Device() uint64 { return r.device }

// Close puts temporarily changed modes back and releases descriptors.
func (r *Root) Close() error {
	err := r.Relock()
	r.Forget()
	unix.Close(r.fd)
	return err
}

// Relock puts temporarily changed modes back. Call it before anything that may
// end the process, such as waiting for the user or writing to a pipe. Access is
// granted again when it is needed.
func (r *Root) Relock() error {
	var first error
	// Reaching a deep folder may open a parent again, hence more than one round.
	for round := 0; len(r.fixed) > 0 && round < 3; round++ {
		paths := make([]string, 0, len(r.fixed))
		for p := range r.fixed {
			paths = append(paths, p)
		}
		sort.Sort(sort.Reverse(sort.StringSlice(paths)))
		for _, p := range paths {
			mode := r.fixed[p]
			delete(r.fixed, p)
			if err := r.Chmod(p, mode); err != nil && !IsGone(err) && first == nil {
				first = err
			}
		}
	}
	r.Forget() // a folder that is locked again has to be opened anew
	return first
}

// Forget drops the cached directory. Call it after removing or creating
// directories.
func (r *Root) Forget() {
	if r.dirfd >= 0 {
		unix.Close(r.dirfd)
	}
	r.dirfd, r.dir = -1, ""
}

func openat(dir int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dir, name, flags|unix.O_CLOEXEC, 0)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

// OpenDirAt opens the folder name inside parent. rel is its path in the root.
func (r *Root) OpenDirAt(parent int, name, rel string) (int, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW
	fd, err := openat(parent, name, flags)
	if err == nil && r.Force {
		// Readable but not searchable folders open fine and then fail later.
		var st unix.Stat_t
		if unix.Fstat(fd, &st) == nil && uint32(st.Mode)&0o500 != 0o500 &&
			int(st.Uid) == os.Geteuid() && os.Geteuid() != 0 {
			unix.Close(fd)
			err = unix.EACCES
		}
	}
	if err == unix.EACCES && r.Force {
		if ferr := r.grant(parent, name, rel); ferr != nil {
			return -1, unix.EACCES
		}
		fd, err = openat(parent, name, flags)
	}
	return fd, err
}

func (r *Root) grant(parent int, name, rel string) error {
	st, err := r.StatAt(parent, name, rel)
	if err != nil {
		return err
	}
	if st.Kind != Dir {
		return unix.ENOTDIR
	}
	if err := chmodAt(parent, name, st.Mode|0o700); err != nil {
		return err
	}
	r.fixed[rel] = st.Mode
	return nil
}

// MakeWritable temporarily lets the owner change a folder.
func (r *Root) MakeWritable(rel string) error {
	if _, ok := r.fixed[rel]; ok {
		return nil
	}
	st, err := r.Lstat(rel)
	if err != nil {
		return err
	}
	if err := r.Chmod(rel, st.Mode|0o700); err != nil {
		return err
	}
	r.fixed[rel] = st.Mode
	return nil
}

// Settled tells the root that rel has its final mode, so Close must not touch
// it any more.
func (r *Root) Settled(rel string) { delete(r.fixed, rel) }

// DirFD returns a descriptor of the folder rel. It stays valid until the next
// call on r.
func (r *Root) DirFD(rel string) (int, error) {
	if rel == "." || rel == "" {
		return r.fd, nil
	}
	if r.dirfd >= 0 && r.dir == rel {
		return r.dirfd, nil
	}
	cur, own, done := r.fd, false, ""
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			if own {
				unix.Close(cur)
			}
			return -1, fmt.Errorf("unsafe path %q", rel)
		}
		done = path.Join(done, part)
		next, err := r.OpenDirAt(cur, part, done)
		if own {
			unix.Close(cur)
		}
		if err != nil {
			return -1, &os.PathError{Op: "open", Path: filepath.Join(r.Path, done), Err: err}
		}
		cur, own = next, true
	}
	r.Forget()
	r.dir, r.dirfd = rel, cur
	return cur, nil
}

// At returns the parent descriptor and base name of rel.
func (r *Root) At(rel string) (int, string, error) {
	if rel == "." || rel == "" {
		return r.fd, ".", nil
	}
	name := path.Base(rel)
	if name == ".." || name == "." || strings.HasPrefix(rel, "/") {
		return -1, "", fmt.Errorf("unsafe path %q", rel)
	}
	fd, err := r.DirFD(path.Dir(rel))
	return fd, name, err
}

// StatAt stats name inside the open folder parent without following links.
func (r *Root) StatAt(parent int, name, rel string) (Stat, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return Stat{}, err
	}
	s := fromUnix(&st)
	if m, ok := r.fixed[rel]; ok {
		s.Mode = m
	}
	return s, nil
}

// Lstat stats rel without following links.
func (r *Root) Lstat(rel string) (Stat, error) {
	fd, name, err := r.At(rel)
	if err != nil {
		return Stat{}, err
	}
	s, err := r.StatAt(fd, name, rel)
	if err != nil {
		return s, r.wrap("lstat", rel, err)
	}
	return s, nil
}

func (r *Root) wrap(op, rel string, err error) error {
	return &os.PathError{Op: op, Path: filepath.Join(r.Path, rel), Err: err}
}

// NamesFD lists an open folder in sorted order, without undocmd's own staging
// folders.
func NamesFD(fd int) ([]string, error) {
	dup, err := openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "dir")
	defer f.Close()
	all, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	names := all[:0]
	for _, n := range all {
		if !strings.HasPrefix(n, StagePrefix) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names, nil
}

// Names lists the folder rel.
func (r *Root) Names(rel string) ([]string, error) {
	fd, err := r.DirFD(rel)
	if err != nil {
		return nil, err
	}
	return NamesFD(fd)
}

// ReadlinkAt returns the target of a symlink.
func ReadlinkAt(parent int, name string) (string, error) {
	for size := 256; ; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(parent, name, buf)
		if err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
}

// Readlink returns the target of the symlink rel.
func (r *Root) Readlink(rel string) (string, error) {
	fd, name, err := r.At(rel)
	if err != nil {
		return "", err
	}
	return ReadlinkAt(fd, name)
}

// Open opens the regular file rel for reading.
func (r *Root) Open(rel string) (*os.File, Stat, error) {
	parent, name, err := r.At(rel)
	if err != nil {
		return nil, Stat{}, err
	}
	// O_NONBLOCK: never hang if the file was swapped for a named pipe.
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK
	fd, err := openat(parent, name, flags)
	if err == unix.EACCES && r.Force {
		if st, serr := r.StatAt(parent, name, rel); serr == nil && st.Kind == File {
			if chmodAt(parent, name, st.Mode|0o400) == nil {
				fd, err = openat(parent, name, flags)
				if cerr := chmodAt(parent, name, st.Mode); cerr != nil && err == nil {
					unix.Close(fd)
					err = cerr
				}
			}
		}
	}
	if err != nil {
		return nil, Stat{}, r.wrap("open", rel, err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(r.Path, rel))
	st, err := FStat(f)
	if err == nil && st.Kind != File {
		err = r.wrap("open", rel, errors.New("not a regular file any more"))
	}
	if err != nil {
		f.Close()
		return nil, Stat{}, err
	}
	return f, st, nil
}

// FStat stats an open file.
func FStat(f *os.File) (Stat, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return Stat{}, err
	}
	return fromUnix(&st), nil
}

// Chmod changes the mode of rel, never through a symlink.
func (r *Root) Chmod(rel string, mode uint32) error {
	if rel == "." {
		return unix.Fchmod(r.fd, mode)
	}
	fd, name, err := r.At(rel)
	if err != nil {
		return err
	}
	if err := chmodAt(fd, name, mode); err != nil {
		return r.wrap("chmod", rel, err)
	}
	return nil
}

// SetMtime changes the modification time of rel, never through a symlink.
func (r *Root) SetMtime(rel string, ns int64) error {
	fd, name, err := r.At(rel)
	if err != nil {
		return err
	}
	return SetMtimeAt(fd, name, ns)
}

// SetMtimeAt is SetMtime relative to an open folder.
func SetMtimeAt(dir int, name string, ns int64) error {
	ts := []unix.Timespec{unix.NsecToTimespec(time.Now().UnixNano()), unix.NsecToTimespec(ns)}
	return unix.UtimesNanoAt(dir, name, ts, unix.AT_SYMLINK_NOFOLLOW)
}

// IsGone reports that a path does not exist, including when one of its parents
// is missing or is not a real folder.
func IsGone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

// Free returns the bytes available to the user on the filesystem of p.
func Free(p string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(p, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// Resolve makes p absolute and resolves symlinks in the part that exists.
func Resolve(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	for cur := abs; ; {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !IsGone(err) || cur == filepath.Dir(cur) {
			return "", err
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = filepath.Dir(cur)
	}
}

// Within returns the slash separated path of p relative to root, and whether p
// is root itself or lies below it.
func Within(root, p string) (string, bool) {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

// StagesFD lists the staging folders in an open folder.
func StagesFD(fd int) ([]string, error) {
	dup, err := openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "dir")
	defer f.Close()
	all, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range all {
		if strings.HasPrefix(n, StagePrefix) {
			out = append(out, n)
		}
	}
	return out, nil
}
