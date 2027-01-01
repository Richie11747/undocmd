//go:build linux || darwin

package cli

import (
	"os"
	"path"
	"strings"

	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/store"
)

// hunk replaces the lines [from, to) of a text.
type hunk struct {
	from, to int
	lines    []string
}

func (h hunk) touches(o hunk) bool { return h.from <= o.to && o.from <= h.to }

func (h hunk) equal(o hunk) bool {
	return h.from == o.from && h.to == o.to && strings.Join(h.lines, "") == strings.Join(o.lines, "")
}

// exactLines keeps line ends, so that joining the lines gives the same bytes.
func exactLines(b []byte) []string {
	l := strings.SplitAfter(string(b), "\n")
	if l[len(l)-1] == "" {
		l = l[:len(l)-1]
	}
	return l
}

// hunksOf returns what turns a into b.
func hunksOf(a, b []string) []hunk {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	var out []hunk
	at, open := pre, false
	for _, l := range myers(a[pre:len(a)-suf], b[pre:len(b)-suf], func(s string) string { return s }) {
		if l.op == ' ' {
			at, open = at+1, false
			continue
		}
		if !open {
			out, open = append(out, hunk{from: at, to: at}), true
		}
		h := &out[len(out)-1]
		if l.op == '-' {
			at++
			h.to = at
		} else {
			h.lines = append(h.lines, l.text)
		}
	}
	return out
}

// patch applies hunks that are sorted and do not touch.
func patch(base []string, hunks []hunk) []byte {
	var out strings.Builder
	at := 0
	write := func(l []string) {
		for _, s := range l {
			out.WriteString(s)
		}
	}
	for _, h := range hunks {
		write(base[at:h.from])
		write(h.lines)
		at = h.to
	}
	write(base[at:])
	return []byte(out.String())
}

// part is a piece of a run that can be taken back on its own: some lines, the
// permissions of a file, or a whole file.
type part struct {
	path string
	edit *edit // nil for a whole file
	hunk int   // index in edit.back, or -1 for the permissions
	want *store.Entry
}

// edit is a text file that the run changed. base is what the run made of it,
// later is what happened to it since, and back leads to the state before.
type edit struct {
	base        []string
	later, back []hunk
	mode        uint32
}

// stuck is a piece that later work built on, so it cannot be taken out.
type stuck struct{ path, why string }

// dissection is a run taken apart.
type dissection struct {
	now     state
	dirs    map[string]*store.Entry // folders before the run
	created []string                // folders that the run created
	parts   []part
	stuck   []stuck
	mtime   int64 // for every file that is put back; build tools look at it
}

func inGit(p string) bool {
	return p == ".git" || strings.HasPrefix(p, ".git/") || strings.Contains(p, "/.git/") || strings.HasSuffix(p, "/.git")
}

// dissect finds what can be taken out of the changes of a run while
// everything that came later stays. after finds the content that the run left
// behind, or returns nil. The history of Git is left alone: what is taken back
// shows up as a new change there, as with "git revert --no-commit".
func dissect(st *store.Store, changes []store.Change, before []store.Entry, now state, mtime int64,
	after func(*store.Entry) *store.Entry) (*dissection, error) {
	d := &dissection{now: now, dirs: map[string]*store.Entry{}, mtime: mtime}
	for i := range before {
		if before[i].Kind == fsx.Dir {
			d.dirs[string(before[i].Path)] = &before[i]
		}
	}
	isFile := func(e *store.Entry) bool { return e != nil && e.Kind == fsx.File && !e.Unreadable }
	isDir := func(e *store.Entry) bool { return e != nil && e.Kind == fsx.Dir }
	for i := range changes {
		c := &changes[i]
		p, b, a := string(c.Path), c.Before, c.After
		if inGit(p) || p == "." {
			continue
		}
		if b == nil && isDir(a) {
			d.created = append(d.created, p)
			continue
		}
		if isDir(b) && a == nil {
			continue // comes back with what was inside
		}
		if same, err := st.Same(b, a); err != nil {
			return nil, err
		} else if same {
			continue // only its time
		}
		var cur *store.Entry
		if f := now[p]; f != nil {
			cur = &f.Entry
		}
		if same, err := st.Same(cur, b); err != nil {
			return nil, err
		} else if same {
			continue // is back already
		}
		untouched, err := st.Same(cur, a)
		if err != nil {
			return nil, err
		}
		if b != nil && !d.fits(p) {
			d.stuck = append(d.stuck, stuck{p, "its folder is something else now"})
			continue
		}
		if isFile(a) && isFile(b) && isFile(cur) {
			left := cur
			if !untouched {
				left = after(a)
			}
			ok, err := d.lines(st, p, b, a, cur, left)
			if err != nil {
				return nil, err
			}
			if ok {
				continue
			}
		}
		if !untouched || (isDir(a) != isDir(b) && a != nil && b != nil) {
			d.stuck = append(d.stuck, stuck{p, "changed again later"})
			continue
		}
		d.parts = append(d.parts, part{path: p, want: b})
	}
	return d, nil
}

// fits reports whether the folders above p can exist.
func (d *dissection) fits(p string) bool {
	for p = path.Dir(p); p != "."; p = path.Dir(p) {
		if f := d.now[p]; f != nil {
			return f.Kind == fsx.Dir
		}
	}
	return true
}

// lines takes a text file apart. It returns false if that is not possible.
func (d *dissection) lines(st *store.Store, p string, b, a, cur, left *store.Entry) (bool, error) {
	var text [3][]string
	for i, e := range []*store.Entry{b, left, cur} {
		if e == nil || e.Object == "" || e.Size > diffLimit {
			return false, nil
		}
		raw, err := os.ReadFile(st.Object(e.Object))
		if err != nil {
			return false, err
		}
		if binary(raw) {
			return false, nil
		}
		text[i] = exactLines(raw)
	}
	e := &edit{base: text[1], back: hunksOf(text[1], text[0]), later: hunksOf(text[1], text[2]), mode: b.Mode}
next:
	for i, h := range e.back {
		for _, l := range e.later {
			if h.equal(l) {
				continue next // is back already
			}
			if h.touches(l) {
				d.stuck = append(d.stuck, stuck{p, "the same lines were changed again later"})
				continue next
			}
		}
		d.parts = append(d.parts, part{path: p, edit: e, hunk: i})
	}
	if a.Mode != b.Mode && cur.Mode == a.Mode {
		d.parts = append(d.parts, part{path: p, edit: e, hunk: -1})
	}
	return true, nil
}

// without returns the project as it is now, but without the given parts.
func (d *dissection) without(parts []part) state {
	out := make(state, len(d.now))
	for p, f := range d.now {
		out[p] = f
	}
	gone := map[string]bool{} // folders that lost a file
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		switch {
		case p.edit != nil:
			f := d.now[p.path]
			e, mode := f.Entry, f.Mode
			hunks, l := []hunk{}, p.edit.later
			// The parts of one file follow each other.
			for ; i < len(parts) && parts[i].path == p.path; i++ {
				if parts[i].hunk < 0 {
					mode = p.edit.mode
					continue
				}
				h := p.edit.back[parts[i].hunk]
				for len(l) > 0 && l[0].from < h.from {
					hunks, l = append(hunks, l[0]), l[1:]
				}
				hunks = append(hunks, h)
			}
			i--
			e.Mode = mode
			out[p.path] = newFile(e, patch(p.edit.base, append(hunks, l...)), d.mtime)
		case p.want == nil:
			delete(out, p.path)
			gone[path.Dir(p.path)] = true
		default:
			e := *p.want
			if e.Kind != fsx.Dir {
				e.Mtime = d.mtime
			}
			out[p.path] = &file{Entry: e}
			for dir := path.Dir(p.path); dir != "." && out[dir] == nil; dir = path.Dir(dir) {
				if was := d.dirs[dir]; was != nil {
					out[dir] = &file{Entry: *was}
				} else {
					out[dir] = &file{Entry: store.Entry{Path: store.Raw(dir), Kind: fsx.Dir, Mode: 0o755}}
				}
			}
		}
	}
	// A folder that the run created goes with its last file.
	if len(gone) > 0 {
		inside := map[string]int{}
		for p := range out {
			inside[path.Dir(p)]++
		}
		for i := len(d.created) - 1; i >= 0; i-- {
			if p := d.created[i]; gone[p] && inside[p] == 0 && out[p] != nil {
				delete(out, p)
				inside[path.Dir(p)]--
				gone[path.Dir(p)] = true
			}
		}
	}
	return out
}

// isTest reports whether a path looks like a test.
func isTest(p string) bool {
	parts := strings.Split(strings.ToLower(p), "/")
	for _, dir := range parts[:len(parts)-1] {
		switch dir {
		case "test", "tests", "spec", "specs", "__tests__", "__snapshots__", "testdata", "e2e":
			return true
		}
	}
	name := parts[len(parts)-1]
	stem := strings.TrimSuffix(name, path.Ext(name))
	for _, s := range []string{"_test", ".test", "-test", "_spec", ".spec", "-spec"} {
		if strings.HasSuffix(stem, s) {
			return true
		}
	}
	return strings.HasPrefix(name, "test_") || name == "conftest.py"
}

// smallest looks for fewer parts that are enough to make works return true. It
// knows that all parts together are enough, and asks at most budget times.
func smallest(parts []part, budget int, works func([]part) (bool, error)) ([]part, error) {
	for n := 2; len(parts) > 1; {
		n = min(n, len(parts))
		found := false
		for _, rest := range []bool{false, true} {
			if rest && n == 2 {
				break // the rest of one half is the other half
			}
			for i := 0; i < n && !found; i++ {
				from, to := i*len(parts)/n, (i+1)*len(parts)/n
				some := parts[from:to]
				if rest {
					some = append(append([]part{}, parts[:from]...), parts[to:]...)
				}
				if budget--; budget < 0 {
					return parts, nil
				}
				ok, err := works(some)
				if err != nil {
					return nil, err
				}
				if ok {
					parts, found = some, true
					if rest {
						n = max(n-1, 2)
					} else {
						n = 2
					}
				}
			}
			if found {
				break
			}
		}
		if !found {
			if n == len(parts) {
				break
			}
			n *= 2
		}
	}
	return parts, nil
}
