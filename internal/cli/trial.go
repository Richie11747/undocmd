//go:build linux || darwin

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Richie11747/undocmd/internal/clone"
	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/store"
)

// file is one path of a state that can be tried out. Its content is a saved
// object, or data if it exists nowhere yet.
type file struct {
	store.Entry
	data []byte
}

func (f *file) content() string {
	if f.Object != "" {
		return f.Object
	}
	return "data " + f.Hash
}

func newFile(e store.Entry, data []byte, mtime int64) *file {
	h := sha256.Sum256(data)
	e.Object, e.Hash, e.Size, e.Mtime = "", hex.EncodeToString(h[:]), int64(len(data)), mtime
	return &file{Entry: e, data: data}
}

// state is the content of a project folder, by path.
type state map[string]*file

// trial is a private copy of a project in which a command can run without
// touching the project. It is brought from one state to the next by replacing
// only what differs.
type trial struct {
	st     *store.Store
	base   string // holds everything of this trial
	live   string // the project
	root   string // its copy
	log    string // output of the last command
	links  []string
	placed map[string]placed
	sigs   chan os.Signal
}

type placed struct {
	content string
	mode    uint32
	info    fs.FileInfo
}

var errStopped = errors.New("stopped; nothing was changed")

func trials(st *store.Store) string { return filepath.Join(st.Dir, "trials") }

// newTrial prepares an empty copy. links are folders without a snapshot that
// the command may need, such as node_modules.
func newTrial(st *store.Store, live string, links []string) (*trial, error) {
	dropTrials(st)
	t := &trial{st: st, live: live, links: links, base: filepath.Join(trials(st), strconv.Itoa(os.Getpid())),
		placed: map[string]placed{}, sigs: make(chan os.Signal, 8)}
	t.root, t.log = filepath.Join(t.base, "copy", filepath.Base(live)), filepath.Join(t.base, "output")
	if err := removeAll(t.base); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(t.root, 0o700); err != nil {
		return nil, err
	}
	signal.Notify(t.sigs, unix.SIGINT, unix.SIGTERM, unix.SIGHUP, unix.SIGQUIT)
	return t, nil
}

// close deletes the copy. It may be called twice.
func (t *trial) close() {
	signal.Stop(t.sigs)
	if err := removeAll(t.base); err != nil {
		warn("cannot delete the copy: %v", err)
	}
}

// dropTrials deletes the copies that killed undocmds left behind.
func dropTrials(st *store.Store) {
	dirs, err := os.ReadDir(trials(st))
	if err != nil {
		return
	}
	for _, d := range dirs {
		if pid, err := strconv.Atoi(d.Name()); err != nil || store.ProcStart(pid) == "" {
			removeAll(filepath.Join(trials(st), d.Name()))
		}
	}
}

// removeAll also deletes folders without write permission.
func removeAll(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() && os.Chmod(p, 0o700) == nil && err != nil {
			// It could not be listed before. Its folders may be locked as well.
			subs, _ := os.ReadDir(p)
			for _, s := range subs {
				if s.IsDir() {
					removeAll(filepath.Join(p, s.Name()))
				}
			}
		}
		return nil
	})
	return os.RemoveAll(dir)
}

func (t *trial) path(rel string) string { return filepath.Join(t.root, filepath.FromSlash(rel)) }

// target is where a link has to point. Links to the project itself must lead
// into the copy.
func (t *trial) target(f *file) string {
	if rel, ok := fsx.Within(t.live, string(f.Target)); ok && filepath.IsAbs(string(f.Target)) {
		return t.path(rel)
	}
	return string(f.Target)
}

// put makes the copy equal to want. The storage must be locked.
func (t *trial) put(want state) error {
	linked := map[string]bool{}
	for _, l := range t.links {
		linked[t.path(l)] = true
	}
	// Remove what does not belong there, including what the last command left.
	kept := map[string]placed{}
	err := filepath.WalkDir(t.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(t.root, p)
		if err != nil {
			return err
		}
		if d.IsDir() && linked[p] {
			return fs.SkipDir
		}
		f := want[filepath.ToSlash(rel)]
		if d.IsDir() && (rel == "." || (f != nil && f.Kind == fsx.Dir)) {
			return os.Chmod(p, 0o700)
		}
		if f != nil && !d.IsDir() && f.Kind != fsx.Dir {
			was, ok := t.placed[filepath.ToSlash(rel)]
			now, err := d.Info()
			if err != nil {
				return err
			}
			if ok && was.content == t.key(f) && was.mode == f.Mode && os.SameFile(was.info, now) &&
				was.info.Size() == now.Size() && was.info.ModTime().Equal(now.ModTime()) && was.info.Mode() == now.Mode() {
				kept[filepath.ToSlash(rel)] = was
				return nil
			}
		}
		if err := removeAll(p); err != nil {
			return err
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	t.placed = kept
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	sort.Strings(names) // folders come before what is inside
	for _, n := range names {
		if err := t.place(n, want[n]); err != nil {
			return fmt.Errorf("cannot prepare a copy: %w", err)
		}
	}
	for _, l := range t.links {
		if parent := want[path.Dir(l)]; parent == nil || parent.Kind != fsx.Dir {
			continue
		}
		if _, err := os.Lstat(t.path(l)); err == nil {
			continue
		}
		if err := mirror(filepath.Join(t.live, filepath.FromSlash(l)), t.path(l)); err != nil {
			return fmt.Errorf("cannot prepare a copy: %w", err)
		}
	}
	for i := len(names) - 1; i >= 0; i-- {
		if f := want[names[i]]; f.Kind == fsx.Dir && f.Mode != 0o700 {
			if err := unix.Chmod(t.path(names[i]), f.Mode); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *trial) key(f *file) string {
	if f.Kind == fsx.Link {
		return "link " + t.target(f)
	}
	return f.content()
}

func (t *trial) place(rel string, f *file) error {
	p := t.path(rel)
	switch f.Kind {
	case fsx.Dir:
		if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		return nil
	case fsx.Link:
		if _, ok := t.placed[rel]; ok {
			return nil
		}
		if err := os.Symlink(t.target(f), p); err != nil {
			return err
		}
	case fsx.File:
		if _, ok := t.placed[rel]; ok {
			return nil
		}
		if f.Object == "" {
			if err := os.WriteFile(p, f.data, 0o600); err != nil {
				return err
			}
		} else {
			src, err := os.Open(t.st.Object(f.Object))
			if errors.Is(err, fs.ErrNotExist) {
				return errors.New("the snapshot was deleted in the meantime, because newer ones took its place")
			}
			if err != nil {
				return err
			}
			_, err = clone.File(src, clone.Cwd, p)
			src.Close()
			if err != nil {
				return err
			}
		}
		if err := unix.Chmod(p, f.Mode); err != nil {
			return err
		}
		when := time.Unix(0, f.Mtime)
		if err := os.Chtimes(p, when, when); err != nil {
			return err
		}
	default:
		return nil // sockets and the like are never saved
	}
	info, err := os.Lstat(p)
	if err != nil {
		return err
	}
	t.placed[rel] = placed{t.key(f), f.Mode, info}
	return nil
}

// mirror makes the installed packages of a project available to its copy. The
// packages are linked, because there can be a lot of them. But links in there
// are made again, because in a workspace they lead to packages of the project,
// and the copy has to use its own.
func mirror(from, to string) error {
	list, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	if err := os.Mkdir(to, 0o700); err != nil {
		return err
	}
	for _, d := range list {
		src, dst := filepath.Join(from, d.Name()), filepath.Join(to, d.Name())
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(src)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
		case d.IsDir() && (d.Name() == ".bin" || strings.HasPrefix(d.Name(), "@")):
			if err := mirror(src, dst); err != nil {
				return err
			}
		case d.Name() == ".cache":
		default:
			if err := os.Symlink(src, dst); err != nil {
				return err
			}
		}
	}
	return nil
}

// run starts the command in the folder dir of the copy and returns its exit
// code. Its output goes to a file.
func (t *trial) run(dir string, args []string) (code int, err error) {
	select {
	case <-t.sigs:
		return 0, errStopped
	default:
	}
	cwd := t.path(dir)
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		return 0, err
	}
	name := args[0]
	if strings.Contains(name, "/") && !filepath.IsAbs(name) {
		name = filepath.Join(cwd, name)
	}
	out, err := os.Create(t.log)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	c := exec.Command(name, args[1:]...)
	c.Args[0] = args[0]
	c.Dir, c.Stdout, c.Stderr = cwd, out, out
	c.Env = append(os.Environ(), "PWD="+cwd)
	// In its own process group everything it started can be stopped with it.
	c.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		fmt.Fprintln(out, err)
		if errors.Is(err, fs.ErrPermission) {
			return 126, nil
		}
		return 127, nil
	}
	stop := func() { unix.Kill(-c.Process.Pid, unix.SIGKILL) }
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err = <-done:
		stop()
	case <-t.sigs:
		stop()
		<-done
		return 0, errStopped
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return 0, err
	}
	if code = c.ProcessState.ExitCode(); code < 0 {
		code = 128
	}
	return code, nil
}

// tail returns the last lines the command printed.
func (t *trial) tail(n int) []string {
	b, err := os.ReadFile(t.log)
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}
