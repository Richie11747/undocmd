//go:build linux || darwin

package cli

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/Richie11747/undocmd/internal/fault"
	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/runner"
	"github.com/Richie11747/undocmd/internal/snapshot"
	"github.com/Richie11747/undocmd/internal/store"
)

// parentEnv tells hooks of an agent that it was started by "undocmd run".
const parentEnv = "UNDOCMD_RUN"

func run(args []string) int {
	var watch []string
loop:
	for len(args) > 0 {
		a := args[0]
		switch {
		case a == "--":
			args = args[1:]
			break loop
		case a == "--watch":
			if len(args) < 2 {
				warn("--watch needs a path")
				return ExitOwn
			}
			watch = append(watch, args[1])
			args = args[2:]
		case strings.HasPrefix(a, "--watch="):
			watch = append(watch, strings.TrimPrefix(a, "--watch="))
			args = args[1:]
		case a == "-h" || a == "--help":
			fmt.Print(usage)
			return 0
		case strings.HasPrefix(a, "-"):
			warn("unknown option %s; put -- before a command that starts with a dash", a)
			return ExitOwn
		default:
			break loop
		}
	}
	if len(args) == 0 {
		warn("which command should I run? Example: undocmd run claude")
		return ExitOwn
	}
	file, code, err := runner.Find(args[0])
	if code == runner.ExitNotFound {
		warn("command not found: %s", show(args[0]))
		warn("pipes and shell built-ins need a shell: undocmd run sh -c '...'; instead of an alias, use the command behind it")
		return code
	}
	if err != nil {
		warn("%v", err)
		return code
	}
	st, m, before, err := protect(watch, args)
	if err != nil {
		warn("%v", err)
		warn("the command was NOT run, because the snapshot could not be made")
		return ExitOwn
	}
	fault.At("ready")

	os.Setenv(parentEnv, strconv.Itoa(m.ID))
	code, release, err := runner.Run(file, args, func(pid int) {
		if err := st.SaveChild(m, pid); err != nil {
			warn("cannot update the record of this run: %v", err)
		}
	})
	defer release()
	if err != nil {
		warn("cannot run %s: %v", show(args[0]), err)
	}
	fault.At("finished")
	if err := finish(st, m, before, code); err != nil {
		warn("cannot record what changed: %v", err)
		warn("undo still works, but cannot tell later edits from this run: undocmd undo %d", m.ID)
	} else if m.Added+m.Modified+m.Deleted > 0 {
		warn("%s. To go back: undocmd undo %d", counts(m), m.ID)
	}
	return code
}

// protect takes the snapshot. The command may only start if it succeeds.
func protect(watch, args []string) (*store.Store, *store.Meta, []store.Entry, error) {
	home, err := store.Location()
	if err != nil {
		return nil, nil, nil, err
	}
	cwd, err := workdir()
	if err != nil {
		return nil, nil, nil, err
	}
	// Check the current folder before creating the storage, so that nothing is
	// ever created inside a project.
	if err := outside(home, cwd); err != nil {
		return nil, nil, nil, err
	}
	st, err := open()
	if err != nil {
		return nil, nil, nil, err
	}
	defer st.Unlock()
	m := &store.Meta{Dir: store.Raw(cwd), PID: os.Getpid(), PIDStart: store.ProcStart(os.Getpid())}
	for _, a := range args {
		m.Args = append(m.Args, store.Raw(a))
	}
	res, err := capture(st, m, home, watch)
	if err != nil {
		return nil, nil, nil, err
	}
	report(m, res)
	return st, m, res.Entries, nil
}

// capture takes the snapshot of a new run in m.Dir and records it. The lock
// must be held.
func capture(st *store.Store, m *store.Meta, home string, watch []string) (*snapshot.Result, error) {
	m.Kind, m.Status = store.KindRun, store.StatusRunning
	if _, err := st.GC(math.MaxInt, math.MaxInt); err != nil { // remains of a killed undocmd
		return nil, err
	}
	fs, done, err := watched(st, m, string(m.Dir), home, watch)
	if err != nil {
		return nil, err
	}
	defer done()

	prev, err := previous(st, m)
	if err != nil {
		return nil, err
	}
	w, err := st.Begin()
	if err != nil {
		return nil, err
	}
	prog := &snapshot.Progress{}
	quiet := progress(prog)
	res, err := snapshot.Take(st, w, fs, prev, prog)
	quiet()
	if err == nil {
		m.Started, m.Files = res.Started, res.Files
		err = w.Commit(m, res.Entries, nil)
	}
	if err != nil {
		w.Abort()
		return nil, err
	}
	dropTrials(st)
	if _, err := st.GC(st.Config.Keep, st.Config.KeepPrompts); err != nil {
		warn("cannot delete old snapshots: %v", err)
	}
	return res, nil
}

// progress shows on a terminal how far a slow snapshot is. The returned
// function erases that line and must be called before anything else is printed.
func progress(p *snapshot.Progress) (stop func()) {
	if !term.IsTerminal(int(os.Stderr.Fd())) || os.Getenv("TERM") == "dumb" {
		return func() {}
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		wait, shown := time.Second, false
		for {
			select {
			case <-quit:
				if shown {
					fmt.Fprint(os.Stderr, "\r\x1b[K")
				}
				return
			case <-time.After(wait):
			}
			wait, shown = 200*time.Millisecond, true
			if total := p.Total.Load(); total == 0 {
				fmt.Fprint(os.Stderr, "\r\x1b[Kundocmd: looking for files...")
			} else {
				fmt.Fprintf(os.Stderr, "\r\x1b[Kundocmd: saved %d of %d files", p.Done.Load(), total)
			}
		}
	}()
	return func() {
		close(quit)
		<-done
	}
}

// errStorage means that a folder cannot be watched, because of where undocmd
// keeps its snapshots.
var errStorage = errors.New("the storage of undocmd is in the way")

type storageError string

func (e storageError) Error() string        { return string(e) }
func (e storageError) Is(target error) bool { return target == errStorage }

func outside(home, root string) error {
	// Compare the folders themselves, not their names: on some disks "Work"
	// and "work" are the same folder.
	ri, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !ri.IsDir() {
		return fmt.Errorf("%s is not a folder", show(root))
	}
	for dir := home; ; dir = filepath.Dir(dir) {
		if hi, err := os.Stat(dir); err == nil && os.SameFile(hi, ri) {
			return storageError(fmt.Sprintf("cannot watch %s, because the snapshots are stored inside it (%s); use undocmd in a project folder",
				show(root), show(home)))
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	if _, in := fsx.Within(home, root); in {
		return storageError(fmt.Sprintf("cannot watch %s, because undocmd stores its snapshots there", show(root)))
	}
	return nil
}

// watched opens the current folder and everything added by --watch or the
// configuration.
func watched(st *store.Store, m *store.Meta, cwd, home string, watch []string) ([]*snapshot.Folder, func(), error) {
	paths := []string{cwd}
	for _, p := range st.Config.Watch {
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			h, err := os.UserHomeDir()
			if err != nil {
				return nil, nil, err
			}
			p = filepath.Join(h, rest)
		}
		if !filepath.IsAbs(p) {
			return nil, nil, fmt.Errorf("config.json: watch path %q must be absolute", p)
		}
		watch = append(watch, p)
	}
	for _, p := range watch {
		real, err := fsx.Resolve(p)
		if err != nil {
			return nil, nil, err
		}
		if err := outside(home, real); err != nil {
			return nil, nil, err
		}
		paths = append(paths, real)
	}
	var all []*snapshot.Folder
	done := func() {
		for _, f := range all {
			f.Close()
		}
	}
	for _, p := range paths {
		r, err := fsx.OpenRoot(p)
		if err != nil {
			done()
			return nil, nil, err
		}
		patterns := append(append([]string{}, snapshot.DefaultIgnore...), st.Config.Ignore...)
		own, err := ignoreFile(r)
		var rules *snapshot.Rules
		if err == nil {
			patterns = append(patterns, own...)
			rules, err = snapshot.Compile(patterns)
		}
		if err != nil {
			r.Close()
			done()
			return nil, nil, fmt.Errorf("%s: %w", show(p), err)
		}
		all = append(all, &snapshot.Folder{Root: r, Rules: rules})
		m.Ignore = append(m.Ignore, patterns)
	}
	// A folder inside another watched one is already covered, unless the outer
	// one leaves it out.
	var keep []*snapshot.Folder
	var ignore [][]string
	for i, f := range all {
		covered := false
		for j, o := range all {
			rel, in := fsx.Within(o.Path, f.Path)
			if i == j || !in {
				continue
			}
			if (rel == "." && j < i) || (rel != "." && !o.Rules.MatchTree(rel)) {
				covered = true
			}
		}
		if covered {
			f.Close()
			continue
		}
		keep, ignore = append(keep, f), append(ignore, m.Ignore[i])
		m.Roots = append(m.Roots, store.Raw(f.Path))
	}
	all, m.Ignore = keep, ignore
	return all, done, nil
}

func ignoreFile(r *fsx.Root) ([]string, error) {
	st, err := r.Lstat(snapshot.IgnoreFile)
	if fsx.IsGone(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if st.Kind != fsx.File {
		return nil, fmt.Errorf("%s must be a regular file", snapshot.IgnoreFile)
	}
	b, err := os.ReadFile(filepath.Join(r.Path, snapshot.IgnoreFile))
	return snapshot.ParseIgnore(b), err
}

// previous finds the newest snapshot of the same folder, whose saved files can
// be used again.
func previous(st *store.Store, m *store.Meta) (snapshot.Previous, error) {
	all, err := st.List()
	if err != nil {
		return snapshot.Previous{}, err
	}
	for _, old := range all {
		if old.Kind != store.KindRun {
			continue
		}
		for _, r := range old.Roots {
			if r == m.Roots[0] {
				entries, err := st.Before(old.ID)
				return snapshot.Previous{Entries: entries, Started: old.Started}, err
			}
		}
	}
	return snapshot.Previous{}, nil
}

func report(m *store.Meta, res *snapshot.Result) {
	var names []string
	for _, r := range m.Roots {
		names = append(names, show(string(r)))
	}
	how := ""
	if res.Copied {
		how = ", full copy"
	}
	warn("run %d: protected %s in %s (%.1f s%s)", m.ID, plural(res.Files, "file", "files"),
		strings.Join(names, ", "), time.Since(time.Unix(0, res.Started)).Seconds(), how)
	var open []store.Skipped
	for _, s := range res.Skipped {
		full := filepath.Join(string(m.Roots[s.Root]), string(s.Path))
		watched := false
		for _, r := range m.Roots {
			watched = watched || string(r) == full
		}
		if !watched {
			open = append(open, s)
		}
	}
	const most = 10
	for i, s := range open {
		if i == most {
			warn("  NOT protected: %d more", len(open)-most)
			break
		}
		warn("  NOT protected: %s (%s)", place(m.Roots, s.Root, string(s.Path)), s.Reason)
	}
}

// finish records what the command changed.
func finish(st *store.Store, m *store.Meta, before []store.Entry, code int) error {
	fs, done, err := folders(m)
	if err != nil {
		return err
	}
	defer done()
	changes, _, err := snapshot.Compare(st, before, m.Started, fs)
	if err != nil {
		return err
	}
	keepAfter(st, m, fs, changes)
	count(m, changes)
	m.Empty = m.Agent != "" && len(changes) == 0
	m.Status, m.Exit, m.Ended = store.StatusDone, code, time.Now().UnixNano()
	if err := st.Finish(m, changes); err != nil {
		m.Status = store.StatusRunning
		return err
	}
	return nil
}

func count(m *store.Meta, changes []store.Change) {
	m.Added, m.Modified, m.Deleted = 0, 0, 0
	for _, c := range changes {
		switch {
		case c.Before == nil:
			m.Added++
		case c.After == nil:
			m.Deleted++
		default:
			m.Modified++
		}
	}
}

func counts(m *store.Meta) string {
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{m.Added, "added"}, {m.Modified, "changed"}, {m.Deleted, "deleted"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	if len(parts) == 0 {
		return "no changes"
	}
	return strings.Join(parts, ", ")
}
