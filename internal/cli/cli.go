//go:build linux || darwin

// Package cli implements the undocmd commands.
package cli

import (
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"golang.org/x/term"

	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/snapshot"
	"github.com/Richie11747/undocmd/internal/store"
)

// Version is set when a release is built.
var Version = ""

// version falls back to what "go install" recorded in the binary.
func version() string {
	if Version != "" {
		return Version
	}
	if b, ok := debug.ReadBuildInfo(); ok && b.Main.Version != "" && b.Main.Version != "(devel)" {
		return b.Main.Version
	}
	return "dev"
}

const usage = `undocmd is Ctrl+Z for files changed by a command or an AI agent.

Usage:
  undocmd run [--watch PATH]... [--] COMMAND [ARGS]...
                      snapshot the current folder, then run the command
  undocmd diff [ID] [--stat] [--file PATH]...
                      show what the run added, changed and deleted
  undocmd undo [ID] [--dry-run] [--file PATH]... [--force] [--yes]
                      go back to the state before the run
  undocmd redo [--yes]
                      reverse the last undo
  undocmd fix [--whole] [--dry-run] [--yes] [--] COMMAND [ARGS]...
                      when a test fails: find the run that broke it and take
                      back only the part that is to blame
  undocmd list        show the history
  undocmd gc [--keep N]
                      delete old snapshots
  undocmd setup claude [--remove]
                      protect every prompt you give to Claude Code

Without an ID, the last run in the current folder is used.
Snapshots are stored in ~/.undocmd and never leave this computer.
`

// ExitOwn is the exit code of "undocmd run" when undocmd itself failed.
const ExitOwn = 125

type usageError string

func (e usageError) Error() string { return string(e) }

// errSilent ends with exit code 1 after the reason was already shown.
var errSilent = errors.New("")

// Main runs undocmd and returns its exit code.
func Main(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	var err error
	switch cmd, rest := args[0], args[1:]; cmd {
	case "run":
		return run(rest)
	case "diff":
		err = diffCmd(rest)
	case "undo":
		err = undoCmd(rest)
	case "redo":
		err = redoCmd(rest)
	case "fix":
		err = fixCmd(rest)
	case "list":
		err = listCmd(rest)
	case "setup":
		err = setupCmd(rest)
	case "hook":
		return hook(rest)
	case "gc":
		err = gcCmd(rest)
	case "help", "-h", "--help":
		fmt.Print(usage)
	case "version", "--version":
		fmt.Println("undocmd", version())
	default:
		err = usageError(fmt.Sprintf("unknown command %q; see undocmd help", cmd))
	}
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		warn("%v", err)
		return 2
	case !errors.Is(err, errSilent):
		warn("%v", err)
	}
	return 1
}

func warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "undocmd: "+format+"\n", args...)
}

type options struct {
	id     int
	bools  map[string]bool
	values map[string][]string
}

// parse reads options and at most one ID, in any order.
func parse(args []string, withID bool, bools, values []string) (*options, error) {
	o := &options{bools: map[string]bool{}, values: map[string][]string{}}
next:
	for i := 0; i < len(args); i++ {
		a := args[i]
		for _, b := range bools {
			if a == b {
				o.bools[b] = true
				continue next
			}
		}
		for _, v := range values {
			if val, ok := strings.CutPrefix(a, v+"="); ok {
				o.values[v] = append(o.values[v], val)
				continue next
			}
			if a == v {
				if i++; i == len(args) {
					return nil, usageError(v + " needs a value")
				}
				o.values[v] = append(o.values[v], args[i])
				continue next
			}
		}
		if withID && o.id == 0 {
			if id, err := strconv.Atoi(a); err == nil && id > 0 {
				o.id = id
				continue
			}
		}
		return nil, usageError(fmt.Sprintf("unexpected argument %q; see undocmd help", a))
	}
	return o, nil
}

// open opens and locks the storage.
func open() (*store.Store, error) {
	st, err := store.Open()
	if err != nil {
		return nil, err
	}
	return st, st.Lock(func() { warn("waiting for another undocmd to finish...") })
}

// workdir returns the current folder, even if it was just deleted.
func workdir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		if dir = os.Getenv("PWD"); dir == "" {
			return "", err
		}
	}
	return fsx.Resolve(dir)
}

func covers(m *store.Meta, dir string) bool {
	for _, r := range m.Roots {
		if _, ok := fsx.Within(string(r), dir); ok {
			return true
		}
	}
	return false
}

// pick finds a run by ID, or the newest one for the current folder.
func pick(all []*store.Meta, id int, skipUndone bool) (*store.Meta, error) {
	if id != 0 {
		for _, m := range all {
			if m.ID == id && m.Kind == store.KindRun {
				return m, nil
			}
		}
		return nil, fmt.Errorf("there is no run %d; see undocmd list", id)
	}
	dir, err := workdir()
	if err != nil {
		return nil, err
	}
	undone := false
	for _, m := range all {
		if m.Kind == store.KindRun && !m.Empty && covers(m, dir) {
			if !m.Undone || !skipUndone {
				return m, nil
			}
			undone = true
		}
	}
	if undone {
		return nil, fmt.Errorf("every run in %s is already undone", show(dir))
	}
	return nil, fmt.Errorf("no run recorded for %s; see undocmd list", show(dir))
}

// folders opens the watched folders of a run. Missing ones are nil.
func folders(m *store.Meta) (list []*snapshot.Folder, done func(), err error) {
	done = func() {
		for _, f := range list {
			if f != nil {
				if err := f.Close(); err != nil {
					warn("%v", err)
				}
			}
		}
	}
	for i, dir := range m.Roots {
		rules, err := snapshot.Compile(m.Ignore[i])
		if err != nil {
			done()
			return nil, nil, err
		}
		r, err := fsx.OpenRoot(string(dir))
		if errors.Is(err, os.ErrNotExist) {
			list = append(list, nil)
			continue
		}
		if err != nil {
			done()
			return nil, nil, err
		}
		r.Force = true
		list = append(list, &snapshot.Folder{Root: r, Rules: rules})
	}
	return list, done, nil
}

// changesOf returns what a run changed. If the run did not end properly, that
// is everything that differs right now.
func changesOf(st *store.Store, m *store.Meta) ([]store.Change, error) {
	if m.Status == store.StatusDone {
		return st.Changes(m.ID)
	}
	before, err := st.Before(m.ID)
	if err != nil {
		return nil, err
	}
	fs, done, err := folders(m)
	if err != nil {
		return nil, err
	}
	defer done()
	changes, _, err := snapshot.Compare(st, before, m.Started, fs)
	return changes, err
}

// show makes a name safe to print: control characters could otherwise move the
// cursor or fake output.
func show(s string) string {
	q := strconv.Quote(s)
	if q[1:len(q)-1] == s {
		return s
	}
	for _, r := range s {
		if !strconv.IsPrint(r) || r == '\uFFFD' {
			return q
		}
	}
	return s
}

// place prints a path relative to its folder, or in full when a run watched
// more than one.
func place(roots []store.Raw, root int, path string) string {
	if len(roots) == 1 {
		return show(path)
	}
	if path == "." {
		return show(string(roots[root]))
	}
	return show(string(roots[root]) + "/" + path)
}

func colour(f *os.File) bool {
	return os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(f.Fd()))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
