//go:build linux || darwin

package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/restore"
	"github.com/Richie11747/undocmd/internal/store"
)

// busy refuses to touch folders in which a command is still running.
func busy(all []*store.Meta, m *store.Meta) error {
	for _, o := range all {
		if !o.Active() || o.ID == m.Parent {
			continue
		}
		for _, r := range m.Roots {
			for _, or := range o.Roots {
				_, a := fsx.Within(string(r), string(or))
				_, b := fsx.Within(string(or), string(r))
				if a || b {
					return fmt.Errorf("run %d (%s) is still running in %s; wait for it or stop it first",
						o.ID, command(o), show(string(or)))
				}
			}
		}
	}
	return nil
}

func undoCmd(args []string) error {
	o, err := parse(args, true, []string{"--dry-run", "--force", "--yes"}, []string{"--file"})
	if err != nil {
		return err
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Unlock()
	all, err := st.List()
	if err != nil {
		return err
	}
	m, err := pick(all, o.id, true)
	if err != nil {
		return err
	}
	if err := busy(all, m); err != nil {
		return err
	}
	changes, err := changesOf(st, m)
	if err != nil {
		return err
	}
	everything := changes
	files := o.values["--file"]
	if changes, err = only(changes, m, files); err != nil {
		return err
	}
	before, err := st.Before(m.ID)
	if err != nil {
		return err
	}
	dirs := map[store.Key]*store.Entry{}
	for i := range before {
		if before[i].Kind == fsx.Dir {
			dirs[before[i].Key()] = &before[i]
		}
	}
	var unfinished *store.Meta
	for _, u := range all {
		if u.Kind == store.KindUndo && u.Target == m.ID && u.Status == store.StatusApplying {
			unfinished = u
			break
		}
	}
	if unfinished != nil && len(files) > 0 {
		if err := covered(st, unfinished, everything, changes); err != nil {
			return err
		}
	}
	if unfinished != nil {
		if changes, err = extras(st, unfinished, changes); err != nil {
			return err
		}
	}
	if unfinished != nil && !o.bools["--dry-run"] {
		if err := restore.Lock(rootsOf(unfinished), unfinished.Opened); err != nil {
			return err
		}
	}
	fmt.Printf("Undo run %d: %s (%s)\n", m.ID, command(m), when(m.Started))
	if m.Open() {
		fmt.Println("This prompt is not finished. Stop the agent first if it is still working, because")
		fmt.Println("everything goes back to the state before the prompt, including your own edits since.")
	} else if m.Status != store.StatusDone {
		fmt.Println("undocmd was killed during this run, so it cannot tell your later edits from the")
		fmt.Println("changes of the command. Everything goes back to the state before the run.")
		if m.ChildPID == 0 {
			fmt.Println("It was killed right when the command started. Make sure that it is not running any more.")
		}
	}
	plan, err := restore.Build(restore.Job{Store: st, Roots: rootsOf(m), Changes: changes, Resume: unfinished != nil,
		Dirs: func(k store.Key) *store.Entry { return dirs[k] }})
	if err != nil {
		return err
	}
	defer closePlan(plan)
	if len(plan.Ops) == 0 && len(plan.Blocked) == 0 {
		printNotes(m.Roots, plan)
		if unfinished != nil && !o.bools["--dry-run"] {
			// Killed after the last step: only the cleanup is left.
			if err := apply(plan, unfinished.ID); err != nil {
				return err
			}
			return undone(st, m, unfinished)
		}
		fmt.Println("Nothing to undo.")
		if len(files) == 0 && len(changes) == 0 {
			for _, older := range all {
				if older.ID < m.ID && older.Kind == store.KindRun && !older.Undone && covers(older, string(m.Dir)) {
					fmt.Printf("This run changed no files. To undo the one before it: undocmd undo %d\n", older.ID)
					break
				}
			}
		} else if len(files) == 0 && !o.bools["--dry-run"] {
			m.Undone = true
			return st.SaveMeta(m)
		}
		return nil
	}
	if ok, err := agree(m.Roots, plan, asking{dry: o.bools["--dry-run"], force: o.bools["--force"], canForce: true, yes: o.bools["--yes"]}); !ok {
		return err
	}
	w, err := st.Begin()
	if err != nil {
		return err
	}
	rec := &store.Meta{Kind: store.KindUndo, Target: m.ID, Status: store.StatusApplying, Partial: len(files) > 0,
		Roots: m.Roots, Dir: m.Dir, Parent: m.Parent, Started: time.Now().UnixNano()}
	var saved []store.Change
	if rec.Opened, err = plan.Opens(); err == nil {
		saved, err = plan.Save(w)
	}
	if err == nil && unfinished != nil {
		saved, err = merge(st, unfinished, saved)
	}
	if err == nil {
		err = w.Commit(rec, nil, saved)
	}
	if err != nil {
		w.Abort()
		return fmt.Errorf("%w; nothing was changed", err)
	}
	if unfinished != nil {
		if err := st.Remove(unfinished.ID); err != nil {
			return err
		}
	}
	if m.Status != store.StatusDone {
		// Freeze what the killed run changed. If this undo gets killed as well,
		// the next one could not find out any more.
		m.Status, m.Exit = store.StatusDone, exitUnknown
		count(m, everything)
		if err := st.Finish(m, everything); err != nil {
			return err
		}
	}
	if err := apply(plan, rec.ID); err != nil {
		return fmt.Errorf("%w\nThe undo is not complete. Run it again to finish, or go back with: undocmd redo", err)
	}
	return undone(st, m, rec)
}

// undone records that the undo rec of the run m is complete.
func undone(st *store.Store, m, rec *store.Meta) error {
	if !rec.Partial {
		m.Undone = true
		if err := st.SaveMeta(m); err != nil {
			return err
		}
	}
	rec.Status = store.StatusDone
	if err := st.SaveMeta(rec); err != nil {
		return err
	}
	fmt.Println("Done. To reverse this: undocmd redo")
	return nil
}

// covered refuses to continue a killed undo with fewer files than it had,
// because the others would stay half restored.
func covered(st *store.Store, old *store.Meta, all, selected []store.Change) error {
	began, err := st.Changes(old.ID)
	if err != nil {
		return err
	}
	left := map[store.Key]bool{}
	for i := range all {
		left[all[i].Key()] = true
	}
	for i := range selected {
		delete(left, selected[i].Key())
	}
	for i := range began {
		if left[began[i].Key()] {
			return fmt.Errorf("an undo or redo of run %[1]d was interrupted; finish it first with undocmd undo %[1]d or undocmd redo", old.Target)
		}
	}
	return nil
}

// extras adds what a killed undo did beyond the changes of the run: folders it
// had to create again, and files it had to move out of the way.
func extras(st *store.Store, old *store.Meta, changes []store.Change) ([]store.Change, error) {
	began, err := st.Changes(old.ID)
	if err != nil {
		return nil, err
	}
	have := map[store.Key]bool{}
	for i := range changes {
		have[changes[i].Key()] = true
	}
	out := append([]store.Change{}, changes...)
	for _, c := range began {
		if !have[c.Key()] {
			out = append(out, store.Change{Root: c.Root, Path: c.Path, Before: c.After, After: c.Before})
		}
	}
	return out, nil
}

// merge combines a killed undo with the one that finishes it, so that redo
// leads all the way back.
func merge(st *store.Store, old *store.Meta, now []store.Change) ([]store.Change, error) {
	first, err := st.Changes(old.ID)
	if err != nil {
		return nil, err
	}
	at := map[store.Key]int{}
	for i := range now {
		at[now[i].Key()] = i
	}
	for _, c := range first {
		i, ok := at[c.Key()]
		if !ok {
			now = append(now, c)
			continue
		}
		cur := now[i].Before
		same, err := st.Same(cur, c.Before)
		if err != nil {
			return nil, err
		}
		// A folder may be here only because the killed undo just created it.
		isDir := func(e *store.Entry) bool { return e != nil && e.Kind == fsx.Dir }
		// The same goes for a file that it already put back, if only its time was
		// changed since, or if it is an index that Git refreshed.
		back, err := st.Same(cur, c.After)
		if err != nil {
			return nil, err
		}
		staged := st.Staged(cur)
		if cur == nil || same || back || (isDir(cur) && (isDir(c.Before) || isDir(c.After))) ||
			(staged != "" && staged == st.Staged(c.After)) {
			now[i].Before = c.Before
		}
	}
	return now, nil
}

func redoCmd(args []string) error {
	o, err := parse(args, false, []string{"--yes"}, nil)
	if err != nil {
		return err
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Unlock()
	all, err := st.List()
	if err != nil {
		return err
	}
	dir, err := workdir()
	if err != nil {
		return err
	}
	var rec, target *store.Meta
	for _, m := range all {
		if rec == nil && m.Kind == store.KindUndo && covers(m, dir) {
			rec = m
		}
	}
	if rec == nil {
		return fmt.Errorf("there is no undo to reverse in %s", show(dir))
	}
	for _, m := range all {
		if m.Kind == store.KindRun && m.ID == rec.Target {
			target = m
		}
	}
	if err := busy(all, rec); err != nil {
		return err
	}
	changes, err := st.Changes(rec.ID)
	if err != nil {
		return err
	}
	what := "undo"
	if rec.Fix != "" {
		what = "fix"
	}
	fmt.Printf("Redo: reverse the %s of run %d (%s)\n", what, rec.Target, when(rec.Started))
	if rec.Status == store.StatusApplying {
		if err := restore.Lock(rootsOf(rec), rec.Opened); err != nil {
			return err
		}
	}
	plan, err := restore.Build(restore.Job{Store: st, Roots: rootsOf(rec), Changes: changes,
		Resume: rec.Status == store.StatusApplying})
	if err != nil {
		return err
	}
	defer closePlan(plan)
	if len(plan.Ops) == 0 && len(plan.Blocked) == 0 {
		printNotes(rec.Roots, plan)
		fmt.Println("The files are already in that state.")
		if rec.Status == store.StatusApplying {
			if err := apply(plan, rec.ID); err != nil { // only the cleanup is left
				return err
			}
		}
	} else {
		if ok, err := agree(rec.Roots, plan, asking{yes: o.bools["--yes"]}); !ok {
			return err
		}
		if rec.Opened, err = plan.Opens(); err != nil {
			return err
		}
		rec.Status = store.StatusApplying
		if err := st.SaveMeta(rec); err != nil {
			return err
		}
		if target != nil && target.Undone {
			target.Undone = false
			if err := st.SaveMeta(target); err != nil {
				return err
			}
		}
		if err := apply(plan, rec.ID); err != nil {
			return fmt.Errorf("%w\nThe redo is not complete. Run it again to finish", err)
		}
	}
	if target != nil && target.Undone {
		target.Undone = false
		if err := st.SaveMeta(target); err != nil {
			return err
		}
	}
	if err := st.Remove(rec.ID); err != nil {
		return err
	}
	fmt.Println("Done.")
	return nil
}

// apply runs the plan without letting Ctrl+C stop it halfway.
func apply(plan *restore.Plan, id int) error {
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, unix.SIGINT, unix.SIGQUIT, unix.SIGTERM, unix.SIGHUP)
	defer signal.Stop(sigs)
	return plan.Apply(id)
}

func closePlan(p *restore.Plan) {
	if err := p.Close(); err != nil {
		warn("%v", err)
	}
}

func rootsOf(m *store.Meta) []string {
	out := make([]string, len(m.Roots))
	for i, r := range m.Roots {
		out[i] = string(r)
	}
	return out
}

// only keeps the changes at or below the given paths.
func only(changes []store.Change, m *store.Meta, files []string) ([]store.Change, error) {
	if len(files) == 0 {
		return changes, nil
	}
	pickKey := map[int]bool{}
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			dir, derr := workdir()
			if derr != nil {
				return nil, derr
			}
			abs = filepath.Join(dir, f)
		}
		parent, err := fsx.Resolve(filepath.Dir(abs))
		if err != nil {
			return nil, err
		}
		full := filepath.Join(parent, filepath.Base(abs))
		inside, found := false, false
		for i, r := range m.Roots {
			rel, ok := fsx.Within(string(r), full)
			if !ok {
				continue
			}
			inside = true
			for j, c := range changes {
				if c.Root == i && (rel == "." || string(c.Path) == rel || strings.HasPrefix(string(c.Path), rel+"/")) {
					pickKey[j], found = true, true
				}
			}
		}
		if !inside {
			return nil, fmt.Errorf("%s is not in a folder watched by run %d", show(f), m.ID)
		}
		if !found {
			return nil, fmt.Errorf("run %d did not change %s", m.ID, show(f))
		}
	}
	var out []store.Change
	for i, c := range changes {
		if pickKey[i] {
			out = append(out, c)
		}
	}
	return out, nil
}

func printNotes(roots []store.Raw, plan *restore.Plan) {
	for _, n := range plan.Kept {
		fmt.Printf("  keep     %s (%s)\n", place(roots, n.Root, n.Path), n.Why)
	}
}

// asking says how to deal with the question before an undo or redo.
type asking struct {
	dry, force, yes bool
	canForce        bool // the command has a --force
}

// agree shows the plan and asks for confirmation.
func agree(roots []store.Raw, plan *restore.Plan, how asking) (bool, error) {
	dry := how.dry
	const most = 40
	shown, times := 0, 0
	for _, o := range plan.Ops {
		verb := "revert "
		switch {
		case o.TimeOnly:
			times++
			continue
		case o.Want == nil:
			verb = "remove "
		case o.Cur == nil:
			verb = "restore"
		}
		if shown++; shown <= most || dry {
			fmt.Printf("  %s  %s\n", verb, place(roots, o.Root, o.Path))
		}
	}
	if shown > most && !dry {
		fmt.Printf("  ... and %d more (--dry-run lists everything)\n", shown-most)
	}
	if times > 0 {
		fmt.Printf("  reset the modification time of %s\n", plural(times, "file", "files"))
	}
	printNotes(roots, plan)
	for _, n := range plan.Blocked {
		fmt.Printf("  BLOCKED  %s (%s)\n", place(roots, n.Root, n.Path), n.Why)
	}
	for _, n := range plan.Conflicts {
		fmt.Printf("  CONFLICT %s (%s)\n", place(roots, n.Root, n.Path), n.Why)
	}
	if dry {
		fmt.Println("Dry run: nothing was changed.")
		return false, nil
	}
	if len(plan.Blocked) > 0 {
		fmt.Println("Nothing was changed.")
		return false, errSilent
	}
	if len(plan.Conflicts) > 0 && !how.force {
		fmt.Printf("Nothing was changed, because %s changed in the meantime.\n",
			plural(len(plan.Conflicts), "path", "paths"))
		if how.canForce {
			fmt.Println("Use --file PATH to undo only some files, or --force to overwrite your edits")
			fmt.Println("(they are saved first, so redo brings them back).")
		} else {
			fmt.Println("Redo never overwrites your edits. It works again once these files are as undo left them.")
		}
		return false, errSilent
	}
	if err := plan.Relock(); err != nil {
		return false, err
	}
	if how.yes {
		return true, nil
	}
	fmt.Print("Continue? [y/N] ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Println()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	fmt.Println("Cancelled. Nothing was changed.")
	return false, errSilent
}
