//go:build linux || darwin

// Package restore moves watched folders from one recorded state to another.
// Undo and redo are the same operation with the states swapped.
package restore

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/Richie11747/undocmd/internal/clone"
	"github.com/Richie11747/undocmd/internal/fault"
	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/snapshot"
	"github.com/Richie11747/undocmd/internal/store"
)

// Job says what to restore. Every change goes from After back to Before.
type Job struct {
	Store   *store.Store
	Roots   []string
	Changes []store.Change
	// Dirs returns the recorded folder at a path, or nil. It is used to
	// recreate missing parents and to put folder timestamps back.
	Dirs func(store.Key) *store.Entry
	// Resume continues an undo that was killed halfway. Paths that are missing
	// right now were removed by it, not by the user.
	Resume bool
}

// Op brings one path from Cur to Want. nil means "absent".
type Op struct {
	Root      int
	Path      string
	Cur, Want *store.Entry
	// TimeOnly marks files whose content is right already.
	TimeOnly bool

	stage string
}

func (o *Op) key() store.Key { return store.Key{Root: o.Root, Path: o.Path} }

// removes reports whether Cur has to go before Want can be put in place.
func (o *Op) removes() bool {
	return o.Cur != nil && (o.Want == nil || (o.Cur.Kind == fsx.Dir) != (o.Want.Kind == fsx.Dir))
}

// Note is a path with an explanation.
type Note struct {
	Root int
	Path string
	Why  string
}

// Plan is everything needed to restore. It keeps the folders open.
type Plan struct {
	Ops       []*Op
	Conflicts []Note // overwritten only with --force
	Blocked   []Note // cannot be done at all
	Kept      []Note // new folders that stay

	job   Job
	roots []*fsx.Root // nil when the folder is missing
	names map[store.Key]map[string]bool
	ops   map[store.Key]*Op
}

// Close releases the folders.
func (p *Plan) Close() error {
	var first error
	for _, r := range p.roots {
		if r != nil {
			if err := r.Close(); err != nil && first == nil {
				first = err
			}
		}
	}
	p.roots = nil
	return first
}

// Relock puts temporarily changed modes back while the plan waits.
func (p *Plan) Relock() error {
	for _, r := range p.roots {
		if r != nil {
			if err := r.Relock(); err != nil {
				return err
			}
		}
	}
	return nil
}

// Build compares the recorded states with the folders as they are now.
func Build(job Job) (*Plan, error) {
	p := &Plan{job: job, names: map[store.Key]map[string]bool{}, ops: map[store.Key]*Op{}}
	for _, dir := range job.Roots {
		r, err := fsx.OpenRoot(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			p.Close()
			return nil, err
		}
		if r != nil {
			r.Force = true
		}
		p.roots = append(p.roots, r)
	}
	if err := p.build(); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func (p *Plan) build() error {
	changes := map[store.Key]*store.Change{}
	for i := range p.job.Changes {
		c := &p.job.Changes[i]
		changes[c.Key()] = c
	}
	for i := range p.job.Changes {
		c := &p.job.Changes[i]
		if err := p.consider(c); err != nil {
			return err
		}
	}
	// Everything that comes back needs its parent folders.
	for _, o := range p.sorted() {
		if o.Want == nil || o.TimeOnly {
			continue
		}
		for dir := path.Dir(o.Path); o.Path != "."; dir = path.Dir(dir) {
			if err := p.needDir(store.Key{Root: o.Root, Path: dir}, changes); err != nil {
				return err
			}
			if dir == "." {
				break
			}
		}
	}
	if err := p.checkDirs(); err != nil {
		return err
	}
	if err := p.checkAliases(); err != nil {
		return err
	}
	p.Ops = p.sorted()
	for _, o := range p.Ops {
		if o.Want != nil && !o.TimeOnly && o.Want.Kind == fsx.File {
			if o.Want.Object == "" && len(p.Conflicts) > 0 {
				// Only its time was reset, so nothing was saved. Now it was
				// edited, and the conflict says so.
				continue
			}
			fi, err := os.Lstat(p.job.Store.Object(o.Want.Object))
			if o.Want.Object == "" || err != nil || fi.Size() != o.Want.Size {
				return fmt.Errorf("the saved content of %s is missing or damaged; nothing was changed", p.full(o.key()))
			}
		}
	}
	return nil
}

func (p *Plan) sorted() []*Op {
	out := make([]*Op, 0, len(p.ops))
	for _, o := range p.ops {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Root != out[j].Root {
			return out[i].Root < out[j].Root
		}
		return out[i].Path < out[j].Path
	})
	return out
}

func (p *Plan) full(k store.Key) string { return filepath.Join(p.job.Roots[k.Root], k.Path) }

func (p *Plan) consider(c *store.Change) error {
	cur, err := p.current(c.Key())
	if err != nil {
		return err
	}
	st := p.job.Store
	o := &Op{Root: c.Root, Path: string(c.Path), Cur: cur, Want: c.Before}
	done, err := st.Same(cur, c.Before)
	if err != nil {
		return err
	}
	if done {
		if cur != nil && cur.Kind == fsx.File && cur.Mtime != c.Before.Mtime {
			o.TimeOnly = true
			p.ops[o.key()] = o
		}
		return nil
	}
	p.ops[o.key()] = o
	expected, err := st.Same(cur, c.After)
	if err != nil || expected {
		return err
	}
	if p.job.Resume {
		// A killed undo or redo leaves paths missing, and folders it created
		// without their final mode.
		isDir := func(e *store.Entry) bool { return e != nil && e.Kind == fsx.Dir }
		if cur == nil || (isDir(cur) && (isDir(c.Before) || isDir(c.After))) {
			return nil
		}
	}
	if p.harmless(cur, c) {
		if b := c.Before; b != nil && b.Kind == fsx.File && b.Object == "" {
			// Only its time was reset, so there is nothing to go back to.
			delete(p.ops, o.key())
		}
		return nil
	}
	p.conflict(o.key(), describe(cur, c.After))
	return nil
}

// harmless reports whether the file was only rewritten by a program that keeps
// notes in it, not by the user: Git refreshes its index even in "git status",
// and Finder saves how a folder is displayed.
func (p *Plan) harmless(cur *store.Entry, c *store.Change) bool {
	if cur == nil || cur.Kind != fsx.File || cur.Unreadable {
		return false
	}
	if path.Base(string(c.Path)) == ".DS_Store" {
		return c.After == nil || c.After.Kind == fsx.File
	}
	now := snapshot.Staged(p.roots[c.Root], string(c.Path))
	return now != "" && (now == p.job.Store.Staged(c.After) || now == p.job.Store.Staged(c.Before))
}

func describe(cur, expected *store.Entry) string {
	switch {
	case cur == nil:
		return "deleted after the run"
	case cur.Unreadable:
		return "cannot be read"
	case expected == nil:
		return "created again after the run"
	case cur.Kind != expected.Kind:
		return "replaced after the run"
	case cur.Kind == fsx.File && (cur.Size != expected.Size || cur.Hash != expected.Hash):
		return "edited after the run"
	case cur.Kind == fsx.Link:
		return "link changed after the run"
	}
	return "permissions changed after the run"
}

func (p *Plan) conflict(k store.Key, why string) {
	p.Conflicts = append(p.Conflicts, Note{k.Root, k.Path, why})
}

// listing returns the exact names in a folder. On case-insensitive disks,
// asking for "a" also finds "A", so a plain lstat is not enough.
func (p *Plan) listing(k store.Key) (map[string]bool, error) {
	if l, ok := p.names[k]; ok {
		return l, nil
	}
	var names []string
	exact, err := p.exists(k)
	if exact {
		names, err = p.roots[k.Root].Names(k.Path)
	}
	if err != nil && !fsx.IsGone(err) {
		return nil, err
	}
	l := make(map[string]bool, len(names))
	for _, n := range names {
		l[n] = true
	}
	p.names[k] = l
	return l, nil
}

// exists reports whether a path exists with exactly this spelling.
func (p *Plan) exists(k store.Key) (bool, error) {
	if p.roots[k.Root] == nil || k.Path == "." {
		return p.roots[k.Root] != nil, nil
	}
	l, err := p.listing(store.Key{Root: k.Root, Path: path.Dir(k.Path)})
	return l[path.Base(k.Path)], err
}

// current reads the state of one path right now.
func (p *Plan) current(k store.Key) (*store.Entry, error) {
	if ok, err := p.exists(k); err != nil || !ok {
		return nil, err
	}
	r := p.roots[k.Root]
	st, err := r.Lstat(k.Path)
	if fsx.IsGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e := &store.Entry{Root: k.Root, Path: store.Raw(k.Path), Kind: st.Kind, Mode: st.Mode, Size: st.Size,
		Mtime: st.Mtime, Ctime: st.Ctime, Dev: st.Dev, Ino: st.Ino}
	switch st.Kind {
	case fsx.File:
		if e.Hash, err = snapshot.HashFile(r, k.Path); errors.Is(err, os.ErrPermission) {
			e.Unreadable, err = true, nil
		}
	case fsx.Link:
		var target string
		target, err = r.Readlink(k.Path)
		e.Target = store.Raw(target)
	}
	return e, err
}

// needDir makes sure that a parent folder exists after the restore.
func (p *Plan) needDir(k store.Key, changes map[store.Key]*store.Change) error {
	if o := p.ops[k]; o != nil {
		if o.Want == nil || o.Want.Kind != fsx.Dir {
			p.Blocked = append(p.Blocked, Note{k.Root, k.Path, "needed as a folder, but the recorded state has none"})
		}
		return nil
	}
	cur, err := p.current(k)
	if err != nil || (cur != nil && cur.Kind == fsx.Dir) {
		return err
	}
	var want *store.Entry
	if p.job.Dirs != nil {
		want = p.job.Dirs(k)
	}
	if want == nil {
		want = &store.Entry{Root: k.Root, Path: store.Raw(k.Path), Kind: fsx.Dir, Mode: 0o755}
	}
	p.ops[k] = &Op{Root: k.Root, Path: k.Path, Cur: cur, Want: want}
	// Creating a missing folder overwrites nothing. If the user removed it, what
	// has to come back inside is a conflict already.
	expected := cur == nil
	if c := changes[k]; c != nil && !expected {
		if expected, err = p.job.Store.Same(cur, c.After); err != nil {
			return err
		}
	}
	if !expected {
		p.conflict(k, describe(cur, want))
	}
	return nil
}

// checkDirs looks for folders that should go but hold files undocmd did not
// expect there.
func (p *Plan) checkDirs() error {
	list := p.sorted()
	for i := len(list) - 1; i >= 0; i-- {
		o := list[i]
		if o.Cur == nil || o.Cur.Kind != fsx.Dir || !o.removes() {
			continue
		}
		l, err := p.listing(o.key())
		if err != nil {
			return err
		}
		var extra []string
		for n := range l {
			c := p.ops[store.Key{Root: o.Root, Path: path.Join(o.Path, n)}]
			if c == nil || !c.removes() {
				extra = append(extra, n)
			}
		}
		if len(extra) == 0 {
			continue
		}
		if o.Want == nil {
			delete(p.ops, o.key())
			p.Kept = append(p.Kept, Note{o.Root, o.Path, "contains files that are not protected or were added later"})
			continue
		}
		// A file has to come back exactly where this folder is.
		sort.Strings(extra)
		for _, n := range extra {
			if err := p.removeTree(store.Key{Root: o.Root, Path: path.Join(o.Path, n)}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Plan) removeTree(k store.Key) error {
	cur, err := p.current(k)
	if err != nil || cur == nil {
		return err
	}
	if cur.Dev != p.roots[k.Root].Device() {
		p.Blocked = append(p.Blocked, Note{k.Root, k.Path, "another filesystem is mounted here"})
		return nil
	}
	p.ops[k] = &Op{Root: k.Root, Path: k.Path, Cur: cur}
	p.conflict(k, "is in the way of a file that has to come back")
	if cur.Kind != fsx.Dir {
		return nil
	}
	l, err := p.listing(k)
	if err != nil {
		return err
	}
	for n := range l {
		if err := p.removeTree(store.Key{Root: k.Root, Path: path.Join(k.Path, n)}); err != nil {
			return err
		}
	}
	return nil
}

// checkAliases catches a file that differs from a restored one only in upper
// and lower case, on disks where both cannot exist.
func (p *Plan) checkAliases() error {
	going := map[[2]uint64]bool{}
	for _, o := range p.ops {
		if o.removes() {
			going[[2]uint64{o.Cur.Dev, o.Cur.Ino}] = true
		}
	}
	for _, o := range p.ops {
		if o.Cur != nil || o.Want == nil || p.roots[o.Root] == nil {
			continue
		}
		st, err := p.roots[o.Root].Lstat(o.Path)
		if err == nil && !going[[2]uint64{st.Dev, st.Ino}] {
			p.Blocked = append(p.Blocked, Note{o.Root, o.Path, "a file whose name differs only in case is in the way"})
		}
	}
	return nil
}

// Opens lists the folders that Apply has to make writable for a moment. It is
// recorded first, so that Lock can put their modes back after a kill.
func (p *Plan) Opens() ([]store.Entry, error) {
	var out []store.Entry
	seen := map[store.Key]bool{}
	for _, o := range p.Ops {
		k := store.Key{Root: o.Root, Path: path.Dir(o.Path)}
		if seen[k] || p.roots[k.Root] == nil {
			continue
		}
		seen[k] = true
		st, err := p.roots[k.Root].Lstat(k.Path)
		if fsx.IsGone(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if st.Kind == fsx.Dir && st.Mode&0o700 != 0o700 {
			out = append(out, store.Entry{Root: k.Root, Path: store.Raw(k.Path), Kind: st.Kind, Mode: st.Mode})
		}
	}
	return out, nil
}

// Lock puts back the modes of folders that a killed undo or redo left open.
func Lock(roots []string, opened []store.Entry) error {
	open := map[int]*fsx.Root{}
	defer func() {
		for _, r := range open {
			r.Close()
		}
	}()
	for i := len(opened) - 1; i >= 0; i-- {
		e := &opened[i]
		r := open[e.Root]
		if r == nil {
			var err error
			if r, err = fsx.OpenRoot(roots[e.Root]); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			r.Force = true
			open[e.Root] = r
		}
		st, err := r.Lstat(string(e.Path))
		if fsx.IsGone(err) || (err == nil && (st.Kind != fsx.Dir || st.Mode != e.Mode|0o700)) {
			continue
		}
		if err != nil {
			return err
		}
		if err := r.Chmod(string(e.Path), e.Mode); err != nil {
			return err
		}
	}
	return nil
}

// Save stores everything the plan is about to overwrite or delete, and returns
// the changes that lead back to it.
func (p *Plan) Save(w *store.Writer) ([]store.Change, error) {
	var need uint64
	for _, o := range p.Ops {
		if o.Cur != nil && o.Cur.Kind == fsx.File && !o.TimeOnly {
			need += uint64(o.Cur.Size)
		}
	}
	out := []store.Change{}
	for _, o := range p.Ops {
		c := store.Change{Root: o.Root, Path: store.Raw(o.Path)}
		if o.Cur != nil && o.Cur.Kind != fsx.Special {
			if o.Cur.Unreadable {
				return nil, fmt.Errorf("%s cannot be read, so it cannot be saved for redo", p.full(o.key()))
			}
			cur := *o.Cur
			if cur.Kind == fsx.File && !o.TimeOnly {
				if _, err := snapshot.Capture(w, p.roots[o.Root], &cur, true); err != nil {
					if errors.Is(err, unix.ENOSPC) {
						err = fmt.Errorf("not enough free space to save the current state (about %s): %w",
							snapshot.Size(int64(need)), err)
					}
					return nil, err
				}
			}
			c.Before = &cur
		}
		if o.Want != nil {
			want := *o.Want
			if _, err := p.job.Store.Hash(&want); err != nil {
				return nil, err
			}
			p.job.Store.Staged(&want)
			want.Object = ""
			c.After = &want
		}
		if c.Before != nil {
			if p.job.Store.Staged(c.Before); o.TimeOnly {
				c.Before.Staged = c.After.Staged
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// Apply changes the folders. Every file is prepared in full first, so running
// out of space is noticed while everything is still untouched. If undocmd is
// killed, running the same undo again finishes the work.
func (p *Plan) Apply(id int) (err error) {
	stage := fsx.StagePrefix + strconv.Itoa(id)
	for i := range p.roots {
		if err := p.openMissing(i); err != nil {
			return err
		}
	}
	defer func() {
		for i, r := range p.roots {
			if r != nil {
				if cerr := p.dropStages(i); err == nil {
					err = cerr
				}
			}
		}
		if err == nil {
			err = p.finish()
		}
	}()
	for i, r := range p.roots {
		if r != nil {
			if err := p.prepare(i, stage); err != nil {
				return err
			}
		}
	}
	fault.At("staged")
	for i := len(p.Ops) - 1; i >= 0; i-- {
		o := p.Ops[i]
		if !o.removes() || o.Path == "." {
			continue
		}
		if err := p.remove(o); err != nil {
			return err
		}
		fault.At("apply")
	}
	for _, r := range p.roots {
		if r != nil {
			r.Forget()
		}
	}
	for _, o := range p.Ops {
		if o.Want == nil || o.Path == "." {
			continue
		}
		if err := p.place(o, stage); err != nil {
			return err
		}
		fault.At("apply")
	}
	return nil
}

// openMissing recreates a watched folder that was deleted itself.
func (p *Plan) openMissing(i int) error {
	if p.roots[i] != nil {
		return nil
	}
	for _, o := range p.Ops {
		if o.Root == i && o.Path == "." && o.Want != nil {
			dir := p.job.Roots[i]
			parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
			if err != nil {
				return fmt.Errorf("cannot recreate %s: %w", dir, err)
			}
			if parent != filepath.Dir(dir) {
				return fmt.Errorf("cannot recreate %s: its parent folder is now a link", dir)
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				return err
			}
			r, err := fsx.OpenRoot(dir)
			if err != nil {
				return err
			}
			r.Force = true
			p.roots[i] = r
		}
	}
	return nil
}

// dropStages removes staging folders, including those of a killed undo.
func (p *Plan) dropStages(i int) error {
	r := p.roots[i]
	fd, err := r.DirFD(".")
	if err != nil {
		return err
	}
	names, err := fsx.StagesFD(fd)
	if err != nil {
		return err
	}
	for _, n := range names {
		files, err := r.Names(n)
		if err != nil {
			return err
		}
		sub, err := r.DirFD(n)
		if err != nil {
			return err
		}
		for _, f := range files {
			if err := unix.Unlinkat(sub, f, 0); err != nil && err != unix.ENOENT {
				return err
			}
		}
		r.Forget()
		err = p.writable(r, ".", func(fd int) error { return unix.Unlinkat(fd, n, unix.AT_REMOVEDIR) })
		if err != nil {
			return err
		}
	}
	return nil
}

// prepare writes all files and links of one folder next to their destination.
func (p *Plan) prepare(i int, stage string) error {
	r := p.roots[i]
	if err := p.dropStages(i); err != nil {
		return err
	}
	var todo []*Op
	for _, o := range p.Ops {
		if o.Root == i && o.Want != nil && !o.TimeOnly && o.Want.Kind != fsx.Dir {
			todo = append(todo, o)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	err := p.writable(r, ".", func(fd int) error { return unix.Mkdirat(fd, stage, 0o700) })
	if err != nil {
		return fmt.Errorf("cannot write to %s: %w", r.Path, err)
	}
	var files []string
	for n, o := range todo {
		o.stage = strconv.Itoa(n)
		fd, err := r.DirFD(stage)
		if err != nil {
			return err
		}
		if o.Want.Kind == fsx.Link {
			if err := unix.Symlinkat(string(o.Want.Target), fd, o.stage); err != nil {
				return err
			}
		} else {
			src, err := os.Open(p.job.Store.Object(o.Want.Object))
			if err != nil {
				return err
			}
			_, err = clone.File(src, fd, o.stage)
			src.Close()
			if err != nil {
				return fmt.Errorf("cannot restore %s: %w", p.full(o.key()), err)
			}
			if err := r.Chmod(path.Join(stage, o.stage), o.Want.Mode); err != nil {
				return err
			}
			files = append(files, o.stage)
		}
		if err := fsx.SetMtimeAt(fd, o.stage, o.Want.Mtime); err != nil {
			return err
		}
	}
	fd, err := r.DirFD(stage)
	if err != nil {
		return err
	}
	return clone.Flush(fd, files)
}

// writable runs fn on a folder, granting write access for a moment if needed.
func (p *Plan) writable(r *fsx.Root, dir string, fn func(fd int) error) error {
	fd, err := r.DirFD(dir)
	if err != nil {
		return err
	}
	err = fn(fd)
	if err != unix.EACCES {
		return err
	}
	if err := r.MakeWritable(dir); err != nil {
		return err
	}
	if fd, err = r.DirFD(dir); err != nil {
		return err
	}
	return fn(fd)
}

// unchanged checks once more, right before the change, that nobody touched the
// path since the plan was shown.
func (p *Plan) unchanged(o *Op) error {
	st, err := p.roots[o.Root].Lstat(o.Path)
	switch {
	case o.Cur == nil && fsx.IsGone(err):
		return nil
	case err != nil:
		return err
	case o.Cur != nil && st.Kind == o.Cur.Kind && st.Ino == o.Cur.Ino &&
		(st.Kind == fsx.Dir || (st.Mtime == o.Cur.Mtime && st.Size == o.Cur.Size)):
		return nil
	}
	return fmt.Errorf("%s changed while undocmd was working; run the same command again", p.full(o.key()))
}

func (p *Plan) remove(o *Op) error {
	if err := p.unchanged(o); err != nil {
		return err
	}
	r := p.roots[o.Root]
	flags := 0
	if o.Cur.Kind == fsx.Dir {
		flags = unix.AT_REMOVEDIR
		r.Forget()
	}
	err := p.writable(r, path.Dir(o.Path), func(fd int) error {
		return unix.Unlinkat(fd, path.Base(o.Path), flags)
	})
	if err != nil {
		return fmt.Errorf("cannot remove %s: %w", p.full(o.key()), err)
	}
	r.Settled(o.Path)
	return nil
}

func (p *Plan) place(o *Op, stage string) error {
	r := p.roots[o.Root]
	if o.TimeOnly {
		if err := p.unchanged(o); err != nil {
			return err
		}
		return r.SetMtime(o.Path, o.Want.Mtime)
	}
	if o.removes() {
		cp := *o
		cp.Cur = nil
		o = &cp
	}
	if o.Want.Kind == fsx.Dir {
		if o.Cur != nil {
			return nil // only its mode differs, see finish
		}
		if err := p.unchanged(o); err != nil {
			return err
		}
		return p.writable(r, path.Dir(o.Path), func(fd int) error {
			return unix.Mkdirat(fd, path.Base(o.Path), 0o700)
		})
	}
	if err := p.unchanged(o); err != nil {
		return err
	}
	root, err := r.DirFD(".")
	if err != nil {
		return err
	}
	from, err := unix.Openat(root, stage, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(from)
	err = p.writable(r, path.Dir(o.Path), func(fd int) error {
		return unix.Renameat(from, o.stage, fd, path.Base(o.Path))
	})
	if err != nil {
		return fmt.Errorf("cannot restore %s: %w", p.full(o.key()), err)
	}
	return nil
}

// finish sets modes and timestamps of folders, deepest first, once nothing
// inside them changes any more.
func (p *Plan) finish() error {
	want := map[store.Key]*store.Entry{}
	for _, o := range p.Ops {
		if o.Want != nil && o.Want.Kind == fsx.Dir {
			want[o.key()] = o.Want
		}
	}
	if p.job.Dirs != nil {
		for i := range p.job.Changes {
			c := &p.job.Changes[i]
			k := store.Key{Root: c.Root, Path: path.Dir(string(c.Path))}
			if d := p.job.Dirs(k); d != nil && want[k] == nil {
				cp := *d
				cp.Mode = ^uint32(0) // time only
				want[k] = &cp
			}
		}
	}
	keys := make([]store.Key, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Path > keys[j].Path })
	for _, k := range keys {
		r, e := p.roots[k.Root], want[k]
		if r == nil {
			continue
		}
		if st, err := r.Lstat(k.Path); err != nil || st.Kind != fsx.Dir {
			continue // kept as something else, or gone again
		}
		if e.Mode != ^uint32(0) {
			if err := r.Chmod(k.Path, e.Mode); err != nil {
				return err
			}
			r.Settled(k.Path)
		}
		if e.Mtime != 0 {
			if err := r.SetMtime(k.Path, e.Mtime); err != nil {
				return err
			}
		}
	}
	for _, o := range p.Ops {
		if o.Path == "." && o.Want == nil && p.roots[o.Root] != nil {
			p.roots[o.Root].Close()
			p.roots[o.Root] = nil
			if err := os.Remove(p.job.Roots[o.Root]); err != nil {
				return err
			}
		}
	}
	return nil
}
