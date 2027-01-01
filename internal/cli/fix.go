//go:build linux || darwin

package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/Richie11747/undocmd/internal/clone"
	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/restore"
	"github.com/Richie11747/undocmd/internal/runner"
	"github.com/Richie11747/undocmd/internal/snapshot"
	"github.com/Richie11747/undocmd/internal/store"
)

// fixBudget is how many more times the command may run to make the part that
// is taken back smaller.
const fixBudget = 24

// keepAfter saves the text files that a run changed the way it left them. With
// them, "undocmd fix" can take out some lines of the run even if the file was
// edited by hand right after. It is only a help, so a failure is no error.
func keepAfter(st *store.Store, m *store.Meta, fs []*snapshot.Folder, changes []store.Change) {
	const most = 2000
	var objects []string
	for i := range changes {
		c := &changes[i]
		b, a := c.Before, c.After
		if b == nil || a == nil || b.Kind != fsx.File || a.Kind != fsx.File || a.Hash == "" ||
			a.Size > diffLimit || b.Size > diffLimit || inGit(string(c.Path)) || fs[c.Root] == nil || len(objects) == most {
			continue
		}
		if same, err := st.Same(b, a); err != nil || same {
			continue
		}
		object, name, err := st.After(m.ID, len(objects)+1)
		if err != nil {
			return
		}
		src, _, err := fs[c.Root].Open(string(c.Path))
		if err != nil {
			continue
		}
		_, err = clone.File(src, clone.Cwd, name)
		src.Close()
		if err != nil {
			os.Remove(name)
			break
		}
		if h, err := st.Hash(&store.Entry{Object: object}); err != nil || h != a.Hash {
			os.Remove(name) // edited just now
			continue
		}
		a.Object = object
		objects = append(objects, object)
	}
	if len(objects) == 0 {
		return
	}
	if err := st.AddRefs(m.ID, objects); err != nil {
		for i := range changes {
			if changes[i].After != nil {
				changes[i].After.Object = ""
			}
		}
	}
}

// fixer finds and takes back what broke a command.
type fixer struct {
	st   *store.Store
	t    *trial
	root string
	dir  string // where the command runs, relative to root
	args []string
	runs []*store.Meta // oldest first
	now  state
	snap *store.Meta // the snapshot of now
	all  []store.Entry
	said []string // the end of what the command printed on the first try
}

func fixCmd(args []string) error {
	opt := map[string]bool{}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		a := args[0]
		args = args[1:]
		if a == "--" {
			break
		}
		if a != "--whole" && a != "--dry-run" && a != "--yes" {
			return usageError(fmt.Sprintf("unknown option %s; see undocmd help", a))
		}
		opt[a] = true
	}
	if len(args) == 0 {
		return usageError("which command fails? Example: undocmd fix npm test")
	}
	if len(args) == 1 && strings.ContainsAny(args[0], " \t\n") {
		args = []string{"sh", "-c", args[0]}
	}
	// A file of the project may be missing because of what broke it, but not a
	// program like npm.
	if !strings.Contains(args[0], "/") {
		if _, _, err := runner.Find(args[0]); err != nil {
			return err
		}
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Unlock()
	f := &fixer{st: st, args: args}
	if err := f.begin(); err != nil {
		return err
	}
	defer f.t.close()
	return f.fix(opt)
}

// rootOf returns which folder of m is root, or -1.
func rootOf(m *store.Meta, root string) int {
	for i, r := range m.Roots {
		if string(r) == root {
			return i
		}
	}
	return -1
}

// begin records the project as it is now and finds the runs to look at.
func (f *fixer) begin() error {
	home, err := store.Location()
	if err != nil {
		return err
	}
	cwd, err := workdir()
	if err != nil {
		return err
	}
	all, err := f.st.List()
	if err != nil {
		return err
	}
	newest, err := pick(all, 0, false)
	if err != nil {
		return err
	}
	for _, r := range newest.Roots {
		if rel, ok := fsx.Within(string(r), cwd); ok && len(r) > len(f.root) {
			f.root, f.dir = string(r), rel
		}
	}
	m := &store.Meta{Dir: store.Raw(f.root), Empty: true}
	m.Parent, _ = strconv.Atoi(os.Getenv(parentEnv))
	if err := f.free(all, m.Parent); err != nil {
		return err
	}
	res, err := capture(f.st, m, home, nil)
	if err != nil {
		return err
	}
	m.Status, m.Ended = store.StatusDone, time.Now().UnixNano()
	if err := f.st.Finish(m, []store.Change{}); err != nil {
		return err
	}
	at := rootOf(m, f.root)
	if at < 0 {
		return fmt.Errorf("%s is watched as a part of %s now; go there", show(f.root), show(string(m.Roots[0])))
	}
	f.snap, f.all, f.now = m, res.Entries, stateOf(rooted(res.Entries, at))
	// Old runs may just have made room for the new snapshot.
	if all, err = f.st.List(); err != nil {
		return err
	}
	for i := len(all) - 1; i >= 0; i-- {
		r := all[i]
		if r.Kind == store.KindRun && !r.Undone && !r.Empty && rootOf(r, f.root) >= 0 && (r.Status == store.StatusDone || r.Open()) {
			f.runs = append(f.runs, r)
		}
	}
	if len(f.runs) == 0 {
		return fmt.Errorf("there is no run in %s to look at; see undocmd list", show(f.root))
	}
	var links []string
	for _, s := range res.Skipped {
		if s.Root == at && filepath.Base(string(s.Path)) == "node_modules" {
			links = append(links, string(s.Path))
		}
	}
	f.t, err = newTrial(f.st, f.root, links)
	return err
}

// free refuses to work in a folder where something else is going on.
func (f *fixer) free(all []*store.Meta, parent int) error {
	for _, u := range all {
		if u.Kind == store.KindUndo && u.Status == store.StatusApplying && rootOf(u, f.root) >= 0 {
			return fmt.Errorf("an undo of run %d was interrupted; finish it first with undocmd redo", u.Target)
		}
	}
	return busy(all, &store.Meta{Roots: []store.Raw{store.Raw(f.root)}, Parent: parent})
}

// rooted keeps the entries of one watched folder.
func rooted(entries []store.Entry, root int) []store.Entry {
	out := entries[:0:0]
	for _, e := range entries {
		if e.Root == root {
			e.Root = 0
			out = append(out, e)
		}
	}
	return out
}

func stateOf(entries []store.Entry) state {
	s := make(state, len(entries))
	for i := range entries {
		s[string(entries[i].Path)] = &file{Entry: entries[i]}
	}
	return s
}

func (f *fixer) before(i int) ([]store.Entry, error) {
	e, err := f.st.Before(f.runs[i].ID)
	return rooted(e, rootOf(f.runs[i], f.root)), err
}

func (f *fixer) command() string {
	if len(f.args) == 3 && f.args[0] == "sh" && f.args[1] == "-c" {
		return clip(show(f.args[2]))
	}
	m := &store.Meta{}
	for _, a := range f.args {
		m.Args = append(m.Args, store.Raw(a))
	}
	return command(m)
}

// works tries the command on a copy in the given state. The storage is free
// for others while the command runs. s is called with the lock held.
func (f *fixer) works(label string, s func() (state, error)) (bool, error) {
	fmt.Printf("  %-68s ", label)
	code, began, err := 0, time.Now(), error(nil)
	want, err := s()
	if err == nil {
		err = f.t.put(want)
	}
	if err == nil {
		f.st.Unlock()
		began = time.Now()
		code, err = f.t.run(f.dir, f.args)
		if lerr := f.st.Lock(func() {}); err == nil {
			err = lerr
		}
	}
	if err != nil {
		fmt.Println()
		return false, err
	}
	if f.said == nil {
		f.said = append([]string{}, f.t.tail(8)...)
	}
	word := "works"
	if code != 0 {
		word = "fails"
	}
	fmt.Printf("%s  (%.1f s)\n", word, time.Since(began).Seconds())
	return code == 0, nil
}

func (f *fixer) output() {
	fmt.Println("\nIts last lines were:")
	for _, l := range f.said {
		fmt.Println("    " + tame(l))
	}
}

func (f *fixer) fix(opt map[string]bool) error {
	fmt.Printf("Trying %s on copies of %s. Your files stay as they are.\n", f.command(), show(f.root))
	ok, err := f.works("now", func() (state, error) { return f.now, nil })
	if err != nil {
		return err
	}
	if ok {
		fmt.Println("It works, so there is nothing to fix.")
		return nil
	}
	f.failed()
	k, err := f.search()
	if err != nil {
		return err
	}
	if k < 0 {
		f.output()
		fmt.Println("\nIt also fails in the older snapshots, so undocmd cannot tell what broke it.")
		fmt.Println("Maybe it needs something that a copy does not have: a skipped folder, or a file")
		fmt.Println("that it looks for under the full path of the project.")
		return errSilent
	}
	run := f.runs[k]
	fmt.Printf("\nIt worked before run %d and not after it:\n  %s (%s)\n\n", run.ID, command(run), when(run.Started))
	d, err := f.take(k)
	if err != nil {
		return err
	}
	parts, note, err := f.blame(d, run, opt["--whole"])
	if err != nil || parts == nil {
		return err
	}
	fmt.Println()
	if note != "" {
		fmt.Println(note)
	}
	return f.apply(run, d, parts, opt)
}

// failed explains how the search goes on.
func (f *fixer) failed() {
	if n := len(f.runs); n > 1 {
		fmt.Printf("It fails. Looking through %d runs for the one that broke it:\n", n)
	} else {
		fmt.Println("It fails. Looking at the only run:")
	}
}

// search returns the newest run before which the command worked, or -1. It
// starts with the newest runs, because tests and tools of long ago may be too
// different to say anything.
func (f *fixer) search() (int, error) {
	tried := map[int]bool{}
	try := func(i int) (bool, error) {
		tried[i] = true
		return f.works(fmt.Sprintf("before %d  %s", f.runs[i].ID, command(f.runs[i])), func() (state, error) {
			e, err := f.before(i)
			return stateOf(e), err
		})
	}
	good, bad := -1, len(f.runs)
	for step := 1; bad > 0; step *= 2 {
		i := max(0, bad-step)
		ok, err := try(i)
		if err != nil {
			return -1, err
		}
		if ok {
			good = i
			break
		}
		bad = i
	}
	// The oldest states may fail for a reason of their own, for example because
	// the test did not exist yet. So look at those that were passed over, too.
	bad0 := len(f.runs)
	for i, more := len(f.runs)-1, 12; good < 0 && i >= 0 && more > 0; i-- {
		if tried[i] {
			bad0 = i
			continue
		}
		more--
		ok, err := try(i)
		if err != nil {
			return -1, err
		}
		if ok {
			good, bad = i, bad0
		}
		bad0 = i
	}
	for good >= 0 && bad-good > 1 {
		mid := (good + bad) / 2
		ok, err := try(mid)
		if err != nil {
			return -1, err
		}
		if ok {
			good = mid
		} else {
			bad = mid
		}
	}
	return good, nil
}

// take takes run k apart.
func (f *fixer) take(k int) (*dissection, error) {
	run := f.runs[k]
	all, err := changesOf(f.st, run)
	if err != nil {
		return nil, err
	}
	at := rootOf(run, f.root)
	var changes []store.Change
	for _, c := range all {
		if c.Root == at {
			changes = append(changes, c)
		}
	}
	before, err := f.before(k)
	if err != nil {
		return nil, err
	}
	later := map[int]state{}
	after := func(e *store.Entry) *store.Entry {
		if e.Object != "" {
			if fi, err := os.Stat(f.st.Object(e.Object)); err == nil && fi.Size() == e.Size {
				return e
			}
		}
		// The next run may have started with exactly this content.
		for i := k + 1; i < len(f.runs); i++ {
			if later[i] == nil {
				b, err := f.before(i)
				if err != nil {
					return nil
				}
				later[i] = stateOf(b)
			}
			if s := later[i][string(e.Path)]; s != nil && s.Kind == fsx.File && s.Size == e.Size {
				if h, err := f.st.Hash(&s.Entry); err == nil && h == e.Hash {
					return &s.Entry
				}
			}
		}
		return nil
	}
	return dissect(f.st, changes, before, f.now, time.Now().UnixNano(), after)
}

// blame finds the parts that have to go. It returns nil after explaining why
// there are none.
func (f *fixer) blame(d *dissection, run *store.Meta, whole bool) (parts []part, note string, err error) {
	try := func(label string, p []part) (bool, error) {
		return f.works(label, func() (state, error) { return d.without(p), nil })
	}
	// Throwing away a test is the easiest way to make tests pass, and the
	// worst. So that is only tried when nothing else helps.
	var code []part
	tests := map[string]bool{}
	for _, p := range d.parts {
		if isTest(p.path) {
			tests[p.path] = true
		} else {
			code = append(code, p)
		}
	}
	ok := false
	if len(code) > 0 && !(whole && len(tests) > 0) {
		label := fmt.Sprintf("now, without run %d", run.ID)
		if len(tests) > 0 {
			label += ", but with its tests"
		}
		if ok, err = try(label, code); err != nil {
			return nil, "", err
		}
		parts = code
	}
	if !ok && len(tests) > 0 {
		if ok, err = try(fmt.Sprintf("now, without run %d", run.ID), d.parts); err != nil {
			return nil, "", err
		}
		if ok {
			parts = d.parts
			names := make([]string, 0, len(tests))
			for t := range tests {
				names = append(names, show(t))
			}
			sort.Strings(names)
			whole = true
			note = "Careful: this also takes back tests that the run added or changed:\n  " + strings.Join(names, "\n  ")
		}
	}
	if !ok {
		f.hopeless(d, run)
		return nil, "", errSilent
	}
	if whole || len(parts) == 1 {
		return parts, note, nil
	}
	fmt.Printf("\nThat helps. Which of its %d changes is to blame?\n", len(parts))
	total := len(parts)
	parts, err = smallest(parts, fixBudget, func(p []part) (bool, error) {
		return try(fmt.Sprintf("now, without %d of them", len(p)), p)
	})
	if err != nil {
		return nil, "", err
	}
	if n := len(parts); n < total {
		note = fmt.Sprintf("Only %d of the %d changes has to go. The rest of run %d stays, and everything after it.", n, total, run.ID)
		if n > 1 {
			note = strings.Replace(note, "has to go", "have to go", 1)
		}
	}
	return parts, note, nil
}

func (f *fixer) hopeless(d *dissection, run *store.Meta) {
	fmt.Println()
	if len(d.parts) > 0 {
		fmt.Printf("Taking back run %d is not enough. Your files were not changed.\n", run.ID)
	} else {
		fmt.Printf("There is nothing of run %d that can be taken back on its own. Your files were not changed.\n", run.ID)
	}
	if len(d.stuck) > 0 {
		fmt.Println("These parts of it cannot be taken out, because later work builds on them:")
		for i, s := range d.stuck {
			if i == 10 {
				fmt.Printf("  ... and %d more\n", len(d.stuck)-i)
				break
			}
			fmt.Printf("  %s (%s)\n", show(s.path), s.why)
		}
	} else {
		fmt.Println("Something else broke it as well: a later run, or an edit outside of undocmd.")
	}
	fmt.Printf("To see what the run did: undocmd diff %d\n", run.ID)
}

// apply shows what will change and does it, if the user agrees.
func (f *fixer) apply(run *store.Meta, d *dissection, parts []part, opt map[string]bool) error {
	f.t.close() // and Ctrl+C works as usual while the user is asked
	want := d.without(parts)
	names := map[string]bool{}
	for p := range f.now {
		names[p] = true
	}
	for p := range want {
		names[p] = true
	}
	var changed []string
	for p := range names {
		if f.now[p] != want[p] {
			changed = append(changed, p)
		}
	}
	sort.Strings(changed)
	if err := f.preview(changed, want); err != nil {
		return err
	}

	all, err := f.st.List()
	if err != nil {
		return err
	}
	parent, _ := strconv.Atoi(os.Getenv(parentEnv))
	if err := f.free(all, parent); err != nil {
		return err
	}
	if err := f.unchanged(); err != nil {
		return err
	}
	w, err := f.st.Begin()
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			w.Abort()
		}
	}()
	changes := make([]store.Change, 0, len(changed))
	for _, p := range changed {
		c := store.Change{Path: store.Raw(p)}
		if n := f.now[p]; n != nil {
			cur := n.Entry
			if _, err := f.st.Hash(&cur); err != nil {
				return err
			}
			c.After = &cur
		}
		if n := want[p]; n != nil {
			e := n.Entry
			if e.Kind == fsx.File && e.Object == "" {
				object, name, err := w.Next()
				if err != nil {
					return err
				}
				if err := os.WriteFile(name, n.data, 0o600); err != nil {
					return err
				}
				e.Object = object
			}
			c.Before = &e
		}
		changes = append(changes, c)
	}
	plan, err := restore.Build(restore.Job{Store: f.st, Roots: []string{f.root}, Changes: changes,
		Dirs: func(k store.Key) *store.Entry {
			if e := want[k.Path]; e != nil && e.Kind == fsx.Dir {
				cp := e.Entry
				cp.Mtime = 0
				return &cp
			}
			return nil
		}})
	if err != nil {
		return err
	}
	defer closePlan(plan)
	roots := []store.Raw{store.Raw(f.root)}
	fmt.Printf("Tested on a copy: with this, %s works.\n", f.command())
	if ok, err := agree(roots, plan, asking{dry: opt["--dry-run"], yes: opt["--yes"]}); !ok {
		return err
	}
	rec := &store.Meta{Kind: store.KindUndo, Target: run.ID, Status: store.StatusApplying, Partial: true, Fix: store.Raw(f.command()),
		Roots: roots, Dir: store.Raw(f.root), Parent: run.Parent, Started: time.Now().UnixNano()}
	var saved []store.Change
	if rec.Opened, err = plan.Opens(); err == nil {
		saved, err = plan.Save(w)
	}
	if err == nil {
		err = w.Commit(rec, nil, saved)
	}
	if err != nil {
		return fmt.Errorf("%w; nothing was changed", err)
	}
	done = true
	if err := apply(plan, rec.ID); err != nil {
		return fmt.Errorf("%w\nThe fix is not complete. Go back with: undocmd redo", err)
	}
	return undone(f.st, run, rec)
}

// unchanged makes sure that what was tested is still what is there.
func (f *fixer) unchanged() error {
	fs, done, err := folders(f.snap)
	if err != nil {
		return err
	}
	defer done()
	changes, _, err := snapshot.Compare(f.st, f.all, f.snap.Started, fs)
	if err != nil {
		return err
	}
	at := rootOf(f.snap, f.root)
	for i := range changes {
		c := &changes[i]
		if c.Root != at || inGit(string(c.Path)) {
			continue
		}
		if same, err := f.st.Same(c.Before, c.After); err != nil {
			return err
		} else if !same {
			return fmt.Errorf("%s changed while the copies were tested; nothing was changed, run the same command again", show(string(c.Path)))
		}
	}
	return nil
}

// preview shows the lines that will change.
func (f *fixer) preview(changed []string, want state) error {
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	d := &differ{out: out, colour: colour(os.Stdout), safe: term.IsTerminal(int(os.Stdout.Fd()))}
	load := func(n *file) ([]string, bool, error) {
		if n == nil {
			return nil, true, nil
		}
		if n.Kind != fsx.File || n.Size > diffLimit {
			return nil, false, nil
		}
		b := n.data
		if n.Object != "" {
			var err error
			if b, err = os.ReadFile(f.st.Object(n.Object)); err != nil {
				return nil, false, err
			}
		}
		return split(b), !binary(b), nil
	}
	const most = 60
	left := most
	for _, p := range changed {
		if (f.now[p] != nil && f.now[p].Kind == fsx.Dir) || (want[p] != nil && want[p].Kind == fsx.Dir) {
			continue
		}
		old, ok1, err := load(f.now[p])
		if err != nil {
			return err
		}
		now, ok2, err := load(want[p])
		if err != nil {
			return err
		}
		if !ok1 || !ok2 {
			continue
		}
		lines, _, _ := diffLines(old, now)
		if len(lines) == 0 {
			continue
		}
		if left -= len(lines); left < 0 {
			fmt.Fprintln(out, "(more lines are not shown)")
			break
		}
		fmt.Fprintln(out, d.paint("33", show(p)))
		d.print(lines)
	}
	return nil
}
