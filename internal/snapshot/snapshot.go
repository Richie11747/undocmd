//go:build linux || darwin

// Package snapshot records the state of watched folders and compares states.
package snapshot

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Richie11747/undocmd/internal/clone"
	"github.com/Richie11747/undocmd/internal/fault"
	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/gitindex"
	"github.com/Richie11747/undocmd/internal/store"
)

// racy is how close to a snapshot a file may have changed for its timestamps
// not to be trusted. Kernel timestamps are coarse, so a second write shortly
// after the first can leave them the same.
const racy = 2 * time.Second

// ErrChanged means that something else modified a file at the wrong moment.
var ErrChanged = errors.New("changed while undocmd was reading it")

// Folder is a watched folder with its ignore rules.
type Folder struct {
	*fsx.Root
	Rules *Rules
}

type scanner struct {
	f       *Folder
	idx     int
	entries []store.Entry
	skipped []store.Skipped
}

// Scan lists a watched folder. With Root.Force set, folders that cannot be
// read are reported as entries instead of failing the scan.
func Scan(idx int, f *Folder) ([]store.Entry, []store.Skipped, error) {
	s := &scanner{f: f, idx: idx}
	st, err := f.Lstat(".")
	if err != nil {
		return nil, nil, err
	}
	s.add(".", st)
	fd, err := f.OpenDirAt(unix.AT_FDCWD, f.Path, ".")
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: f.Path, Err: err}
	}
	defer unix.Close(fd)
	err = s.dir(fd, ".")
	return s.entries, s.skipped, err
}

func (s *scanner) add(rel string, st fsx.Stat) *store.Entry {
	s.entries = append(s.entries, store.Entry{
		Root: s.idx, Path: store.Raw(rel), Kind: st.Kind, Mode: st.Mode, Size: st.Size,
		Mtime: st.Mtime, Ctime: st.Ctime, Dev: st.Dev, Ino: st.Ino,
	})
	return &s.entries[len(s.entries)-1]
}

func (s *scanner) skip(rel, why string) {
	s.skipped = append(s.skipped, store.Skipped{Root: s.idx, Path: store.Raw(rel), Reason: why})
}

func (s *scanner) fail(op, rel string, err error) error {
	return &os.PathError{Op: op, Path: filepath.Join(s.f.Path, rel), Err: err}
}

func (s *scanner) dir(fd int, rel string) error {
	names, err := fsx.NamesFD(fd)
	if err != nil {
		return s.fail("read", rel, err)
	}
	for _, name := range names {
		p := path.Join(rel, name)
		st, err := s.f.StatAt(fd, name, p)
		if err == unix.ENOENT {
			continue // deleted a moment ago
		}
		if err != nil {
			return s.fail("lstat", p, err)
		}
		if s.f.Rules.Match(p, st.Kind == fsx.Dir) {
			s.skip(p, "ignored")
			continue
		}
		switch st.Kind {
		case fsx.File:
			s.add(p, st)
		case fsx.Special:
			s.skip(p, "socket, pipe or device")
			if s.f.Force {
				s.add(p, st)
			}
		case fsx.Link:
			target, err := fsx.ReadlinkAt(fd, name)
			if err == unix.ENOENT || err == unix.EINVAL {
				continue
			}
			if err != nil {
				return s.fail("readlink", p, err)
			}
			s.add(p, st).Target = store.Raw(target)
		case fsx.Dir:
			if st.Dev != s.f.Device() {
				s.skip(p, "another filesystem is mounted here")
				continue
			}
			sub, err := s.f.OpenDirAt(fd, name, p)
			if err == unix.ENOENT {
				continue
			}
			if err != nil {
				if s.f.Force && (err == unix.EACCES || err == unix.EPERM) {
					s.add(p, st).Unreadable = true
					continue
				}
				return s.fail("open", p, err)
			}
			s.add(p, st)
			err = s.dir(sub, p)
			unix.Close(sub)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Capture saves the content of the regular file e as a new object. With exact
// set, the file must still be the one described by e. Otherwise e is updated
// to match what was really saved.
func Capture(w *store.Writer, r *fsx.Root, e *store.Entry, exact bool) (cow bool, err error) {
	const attempts = 3
	for try := 1; ; try++ {
		f, st, err := r.Open(string(e.Path))
		if err != nil {
			return false, err
		}
		if exact && (st.Ino != e.Ino || st.Size != e.Size || st.Mtime != e.Mtime) {
			f.Close()
			return false, fmt.Errorf("%s: %w", filepath.Join(r.Path, string(e.Path)), ErrChanged)
		}
		id, file, err := w.Next()
		if err != nil {
			f.Close()
			return false, err
		}
		cow, err := clone.File(f, clone.Cwd, file)
		var now fsx.Stat
		if err == nil {
			now, err = fsx.FStat(f)
		}
		f.Close()
		if err != nil {
			return false, err
		}
		saved, err := os.Lstat(file)
		if err != nil {
			return false, err
		}
		// A clone is a consistent copy even if the file changes right after.
		stable := now.Mtime == st.Mtime && now.Ctime == st.Ctime && now.Size == st.Size
		if (stable && saved.Size() == st.Size) || (cow && !exact && try == attempts) {
			e.Object, e.Size = id, saved.Size()
			e.Mtime, e.Ctime, e.Ino, e.Dev = st.Mtime, st.Ctime, st.Ino, st.Dev
			if !exact {
				e.Mode = st.Mode
			}
			return cow, nil
		}
		os.Remove(file)
		if exact || try == attempts {
			return false, fmt.Errorf("%s: %w", filepath.Join(r.Path, string(e.Path)), ErrChanged)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Previous is an earlier snapshot whose objects can be used again.
type Previous struct {
	Entries []store.Entry
	Started int64
}

type inode struct {
	dev, ino           uint64
	size, mtime, ctime int64
}

func inodeOf(e *store.Entry) inode { return inode{e.Dev, e.Ino, e.Size, e.Mtime, e.Ctime} }

// Result is a finished snapshot.
type Result struct {
	Entries []store.Entry
	Skipped []store.Skipped
	Started int64
	Files   int
	Copied  bool // some contents had to be copied byte by byte
}

// Progress can be read while Take is working. Total is 0 until it is known.
type Progress struct{ Done, Total atomic.Int64 }

// Take snapshots all folders. On error nothing usable was saved.
func Take(st *store.Store, w *store.Writer, folders []*Folder, prev Previous, prog *Progress) (*Result, error) {
	res := &Result{Started: time.Now().UnixNano()}
	known := map[inode]string{}
	for i := range prev.Entries {
		e := &prev.Entries[i]
		if e.Object != "" && e.Ctime < prev.Started-int64(racy) {
			known[inodeOf(e)] = e.Object
		}
	}
	var need uint64
	for i, f := range folders {
		entries, skipped, err := Scan(i, f)
		if err != nil {
			return nil, err
		}
		var bytes int64
		var sample *store.Entry
		for j := range entries {
			e := &entries[j]
			if e.Kind != fsx.File {
				continue
			}
			res.Files++
			if obj, ok := known[inodeOf(e)]; ok {
				if fi, err := os.Lstat(st.Object(obj)); err == nil && fi.Size() == e.Size {
					e.Object = obj
					continue
				}
			}
			bytes += e.Size
			if e.Size > 0 && (sample == nil || e.Size < sample.Size) {
				sample = e
			}
		}
		if bytes > 0 && !canClone(w, f.Root, sample) {
			need += uint64(bytes)
		}
		res.Entries = append(res.Entries, entries...)
		res.Skipped = append(res.Skipped, skipped...)
	}
	// Room for block rounding, the file list and what comes after the run.
	need += uint64(len(res.Entries))*1024 + need/50 + 4<<20
	free, err := fsx.Free(st.Dir)
	if err != nil {
		return nil, err
	}
	if free < need {
		return nil, fmt.Errorf("not enough free space in %s: the snapshot needs about %s, only %s is free",
			st.Dir, Size(int64(need)), Size(int64(free)))
	}
	todo := 0
	for i := range res.Entries {
		if e := &res.Entries[i]; e.Kind == fsx.File && e.Object == "" {
			todo++
		}
	}
	prog.Total.Store(int64(todo))
	kept := res.Entries[:0]
	for _, e := range res.Entries {
		if e.Kind == fsx.File && e.Object == "" {
			cow, err := Capture(w, folders[e.Root].Root, &e, false)
			if fsx.IsGone(err) {
				if _, serr := folders[e.Root].Lstat(string(e.Path)); fsx.IsGone(serr) {
					res.Files--
					continue // deleted since the scan, for example a lock file
				}
			}
			if err != nil {
				return nil, err
			}
			if !cow && e.Size > 0 {
				res.Copied = true
			}
			prog.Done.Add(1)
			fault.At("snapshot")
		}
		kept = append(kept, e)
	}
	res.Entries = kept
	return res, nil
}

func canClone(w *store.Writer, r *fsx.Root, sample *store.Entry) bool {
	if sample == nil {
		return false
	}
	e := *sample
	_, file, err := w.Next()
	if err != nil {
		return false
	}
	f, _, err := r.Open(string(e.Path))
	if err != nil {
		return false
	}
	defer f.Close()
	ok := clone.Works(f, file)
	os.Remove(file)
	return ok
}

// Size formats a number of bytes.
func Size(n int64) string {
	const units = "KMGTPE"
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/1024, 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %ciB", v, units[i])
}

// HashFile returns the content hash of rel.
func HashFile(r *fsx.Root, rel string) (string, error) {
	f, _, err := r.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return store.HashReader(f)
}

// Staged returns what rel stages if it is an index of Git, or nothing.
func Staged(r *fsx.Root, rel string) string {
	if !gitindex.Is(rel) {
		return ""
	}
	f, _, err := r.Open(rel)
	if err != nil {
		return ""
	}
	defer f.Close()
	return gitindex.Digest(f)
}

// Compare finds what changed since a snapshot. folders[i] is nil when that
// folder does not exist any more. Folder timestamps are not compared, because
// they change with every file inside.
func Compare(st *store.Store, before []store.Entry, started int64, folders []*Folder) ([]store.Change, []store.Skipped, error) {
	live := map[store.Key]*store.Entry{}
	var order []*store.Entry
	var skipped []store.Skipped
	for i, f := range folders {
		if f == nil {
			continue
		}
		entries, sk, err := Scan(i, f)
		if err != nil {
			return nil, nil, err
		}
		skipped = append(skipped, sk...)
		for j := range entries {
			e := &entries[j]
			live[e.Key()] = e
			order = append(order, e)
		}
	}
	var out []store.Change
	seen := make(map[store.Key]bool, len(before))
	hidden := func(k store.Key) bool {
		for p := path.Dir(k.Path); p != "."; p = path.Dir(p) {
			if e := live[store.Key{Root: k.Root, Path: p}]; e != nil {
				return e.Unreadable
			}
		}
		return false
	}
	for i := range before {
		b := &before[i]
		k := b.Key()
		seen[k] = true
		a := live[k]
		if a == nil {
			if !hidden(k) {
				out = append(out, store.Change{Root: b.Root, Path: b.Path, Before: b})
			}
			continue
		}
		if a.Kind == fsx.File {
			if b.Kind == fsx.File && inodeOf(a) == inodeOf(b) && a.Mode == b.Mode && b.Ctime < started-int64(racy) {
				continue
			}
			if err := addHash(folders[b.Root], a); err != nil {
				return nil, nil, err
			}
		}
		same, err := st.Same(a, b)
		if err != nil {
			return nil, nil, err
		}
		if !same || (b.Kind == fsx.File && a.Mtime != b.Mtime) {
			out = append(out, store.Change{Root: b.Root, Path: b.Path, Before: b, After: a})
		}
	}
	for _, a := range order {
		if seen[a.Key()] || a.Kind == fsx.Special {
			continue
		}
		if a.Kind == fsx.File {
			if err := addHash(folders[a.Root], a); err != nil {
				return nil, nil, err
			}
		}
		out = append(out, store.Change{Root: a.Root, Path: a.Path, After: a})
	}
	return out, skipped, nil
}

func addHash(f *Folder, e *store.Entry) error {
	h, err := HashFile(f.Root, string(e.Path))
	switch {
	case err == nil:
		e.Hash = h
		e.Staged = Staged(f.Root, string(e.Path))
	case errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) || fsx.IsGone(err):
		// Belongs to somebody else, or vanished just now. It will show up as
		// a conflict instead of being overwritten.
		e.Unreadable = true
	default:
		return err
	}
	return nil
}
