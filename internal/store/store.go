//go:build linux || darwin

// Package store keeps snapshots and their history in ~/.undocmd.
//
//	config.json          settings
//	sessions/<id>        what an agent session was asked and told
//	lock                 held while snapshots are taken, applied or removed
//	seq                  last used ID
//	runs/<id>/meta.json  what was run, when, and how it ended
//	runs/<id>/child      process of the command
//	runs/<id>/before     state before the command (JSON lines, compressed)
//	runs/<id>/changes    what the command changed (JSON lines, compressed)
//	runs/<id>/refs       objects the record needs
//	objects/<id>/<n>     immutable file contents, first saved by record <id>
//
// Folders are 0700 and files 0600. Original modes live in the metadata.
package store

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/gitindex"
)

// How many runs, and how many prompts to an agent, are kept unless configured
// otherwise.
const (
	DefaultKeep        = 20
	DefaultKeepPrompts = 50
)

const tmpPrefix = ".tmp-"

// Config is ~/.undocmd/config.json.
type Config struct {
	Keep        int      `json:"keep"`
	KeepPrompts int      `json:"keep_prompts"`
	Watch       []string `json:"watch"`
	Ignore      []string `json:"ignore"`
}

// Store is the snapshot storage.
type Store struct {
	Dir    string
	Config Config
	lock   *os.File
}

func alive(pid int, start string) bool {
	return pid > 0 && start != "" && ProcStart(pid) == start
}

// Location returns the storage folder without creating it.
func Location() (string, error) {
	dir := os.Getenv("UNDOCMD_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".undocmd")
	}
	return fsx.Resolve(dir)
}

// Open opens the storage, creating it when needed.
func Open() (*Store, error) {
	dir, err := Location()
	if err != nil {
		return nil, err
	}
	s := &Store{Dir: dir}
	for _, d := range []string{dir, s.path("runs"), s.path("objects")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
		st, err := os.Stat(d)
		if err != nil {
			return nil, err
		}
		if st.Mode().Perm() != 0o700 {
			if err := os.Chmod(d, 0o700); err != nil {
				return nil, fmt.Errorf("cannot make %s private: %w", d, err)
			}
		}
	}
	s.Config.Keep, s.Config.KeepPrompts = DefaultKeep, DefaultKeepPrompts
	b, err := os.ReadFile(s.path("config.json"))
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s.Config); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path("config.json"), err)
		}
		if s.Config.Keep < 1 || s.Config.KeepPrompts < 1 {
			return nil, fmt.Errorf("%s: keep and keep_prompts must be at least 1", s.path("config.json"))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return s, nil
}

func (s *Store) path(parts ...string) string {
	return filepath.Join(append([]string{s.Dir}, parts...)...)
}

func (s *Store) runDir(id int) string { return s.path("runs", strconv.Itoa(id)) }

// Lock waits until no other undocmd uses the storage. waiting is called once
// if it has to wait.
func (s *Store) Lock(waiting func()) error {
	f, err := os.OpenFile(s.path("lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	how := unix.LOCK_EX | unix.LOCK_NB
	for {
		err = unix.Flock(int(f.Fd()), how)
		switch err {
		case nil:
			s.lock = f
			return nil
		case unix.EINTR:
		case unix.EWOULDBLOCK:
			waiting()
			how = unix.LOCK_EX
		default:
			f.Close()
			return fmt.Errorf("cannot lock %s: %w", s.Dir, err)
		}
	}
}

// Unlock releases the lock.
func (s *Store) Unlock() {
	if s.lock != nil {
		s.lock.Close()
		s.lock = nil
	}
}

// writeFile replaces a file in the store atomically.
func writeFile(name string, write func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(name), tmpPrefix)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	w := bufio.NewWriterSize(f, 1<<16)
	err = write(w)
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), name)
	}
	return err
}

func writeLines[T any](name string, items []T) error {
	return writeFile(name, func(w io.Writer) error {
		z, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		enc := json.NewEncoder(z)
		for i := range items {
			if err := enc.Encode(&items[i]); err != nil {
				return err
			}
		}
		return z.Close()
	})
}

func readLines[T any](name string) ([]T, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	in := bufio.NewReaderSize(f, 1<<16)
	dec := json.NewDecoder(in)
	if magic, _ := in.Peek(2); string(magic) == "\x1f\x8b" { // else written before v0.1.0-rc.5
		z, err := gzip.NewReader(in)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		dec = json.NewDecoder(bufio.NewReaderSize(z, 1<<16))
	}
	var out []T
	for {
		var v T
		if err := dec.Decode(&v); err == io.EOF {
			return out, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, v)
	}
}

// Writer saves the objects of one new record.
type Writer struct {
	ID   int
	s    *Store
	n    int
	made bool
}

// Begin reserves the next ID. The lock must be held.
func (s *Store) Begin() (*Writer, error) {
	last := 0
	if b, err := os.ReadFile(s.path("seq")); err == nil {
		last, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	for _, sub := range []string{"runs", "objects"} {
		names, err := os.ReadDir(s.path(sub))
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			if id, err := strconv.Atoi(n.Name()); err == nil && id > last {
				last = id
			}
		}
	}
	id := last + 1
	err := writeFile(s.path("seq"), func(w io.Writer) error {
		_, err := fmt.Fprintln(w, id)
		return err
	})
	return &Writer{ID: id, s: s}, err
}

// Next returns the name and location for the next object.
func (w *Writer) Next() (id, file string, err error) {
	if !w.made {
		if err := os.Mkdir(w.s.path("objects", strconv.Itoa(w.ID)), 0o700); err != nil {
			return "", "", err
		}
		w.made = true
	}
	w.n++
	id = fmt.Sprintf("%d/%d", w.ID, w.n)
	return id, w.s.Object(id), nil
}

// Abort removes everything the writer saved.
func (w *Writer) Abort() {
	os.RemoveAll(w.s.path("objects", strconv.Itoa(w.ID)))
	os.RemoveAll(w.s.path("runs", tmpPrefix+strconv.Itoa(w.ID)))
}

// Commit makes the record visible in one step.
func (w *Writer) Commit(m *Meta, before []Entry, changes []Change) error {
	tmp := w.s.path("runs", tmpPrefix+strconv.Itoa(w.ID))
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return err
	}
	m.ID = w.ID
	refs := func(out io.Writer) error {
		add := func(e *Entry) error {
			if e == nil || e.Object == "" {
				return nil
			}
			_, err := fmt.Fprintln(out, e.Object)
			return err
		}
		for i := range before {
			if err := add(&before[i]); err != nil {
				return err
			}
		}
		for i := range changes {
			if err := add(changes[i].Before); err != nil {
				return err
			}
		}
		return nil
	}
	if err := writeFile(filepath.Join(tmp, "refs"), refs); err != nil {
		return err
	}
	if before != nil {
		if err := writeLines(filepath.Join(tmp, "before"), before); err != nil {
			return err
		}
	}
	if changes != nil {
		if err := writeLines(filepath.Join(tmp, "changes"), changes); err != nil {
			return err
		}
	}
	if err := writeMeta(tmp, m); err != nil {
		return err
	}
	return os.Rename(tmp, w.s.runDir(w.ID))
}

func writeMeta(dir string, m *Meta) error {
	return writeFile(filepath.Join(dir, "meta.json"), func(w io.Writer) error {
		return json.NewEncoder(w).Encode(m)
	})
}

// SaveMeta updates the metadata of an existing record.
func (s *Store) SaveMeta(m *Meta) error { return writeMeta(s.runDir(m.ID), m) }

// SaveChild records the process of a command that was just started, so that
// undo knows it is running even if undocmd gets killed. Every moment counts,
// which is why this does not wait for the disk: a process does not survive a
// power cut anyway.
func (s *Store) SaveChild(m *Meta, pid int) error {
	m.ChildPID, m.ChildStart = pid, ProcStart(pid)
	return os.WriteFile(filepath.Join(s.runDir(m.ID), "child"), []byte(strconv.Itoa(pid)+" "+m.ChildStart), 0o600)
}

func (s *Store) loadChild(m *Meta) {
	b, err := os.ReadFile(filepath.Join(s.runDir(m.ID), "child"))
	if err != nil {
		return
	}
	if pid, start, ok := strings.Cut(string(b), " "); ok && m.ChildPID == 0 {
		m.ChildPID, _ = strconv.Atoi(pid)
		m.ChildStart = start
	}
}

// Finish stores what a run changed.
func (s *Store) Finish(m *Meta, changes []Change) error {
	if err := writeLines(filepath.Join(s.runDir(m.ID), "changes"), changes); err != nil {
		return err
	}
	return s.SaveMeta(m)
}

// Object returns the location of a saved object.
func (s *Store) Object(id string) string { return s.path("objects", filepath.FromSlash(id)) }

// Before loads the state before a run.
func (s *Store) Before(id int) ([]Entry, error) {
	return readLines[Entry](filepath.Join(s.runDir(id), "before"))
}

// Changes loads what a finished run, or an undo, changed.
func (s *Store) Changes(id int) ([]Change, error) {
	return readLines[Change](filepath.Join(s.runDir(id), "changes"))
}

// List returns all records, newest first.
func (s *Store) List() ([]*Meta, error) {
	dirs, err := os.ReadDir(s.path("runs"))
	if err != nil {
		return nil, err
	}
	var out []*Meta
	for _, d := range dirs {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(s.path("runs", d.Name(), "meta.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue // being removed by another undocmd
		}
		if err != nil {
			return nil, err
		}
		m := &Meta{}
		if err := json.Unmarshal(b, m); err != nil {
			return nil, fmt.Errorf("record %s is damaged: %w", d.Name(), err)
		}
		if m.Status == StatusRunning {
			s.loadChild(m)
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// Remove deletes one record. Its objects go with the next Sweep.
func (s *Store) Remove(id int) error {
	trash := s.path("runs", tmpPrefix+"trash-"+strconv.Itoa(id))
	if err := os.Rename(s.runDir(id), trash); err != nil {
		return err
	}
	return os.RemoveAll(trash)
}

// GC keeps the newest keep runs and prompts, everything still running, and the
// newest undo so that redo keeps working. The lock must be held.
func (s *Store) GC(keep, prompts int) (removed int, err error) {
	all, err := s.List()
	if err != nil {
		return 0, err
	}
	kept := map[int]bool{}
	runs, asked, undos := 0, 0, 0
	var drop []int
	newer := map[Raw]bool{} // folders with a newer snapshot
	for _, m := range all {
		if m.Kind != KindRun {
			continue
		}
		n, most := &runs, keep
		if m.Agent != "" {
			n, most = &asked, prompts
		}
		if m.Empty {
			// Only of use for as long as it is the newest snapshot.
			if most > 0 && !newer[m.Roots[0]] {
				kept[m.ID] = true
			} else {
				drop = append(drop, m.ID)
			}
			newer[m.Roots[0]] = true
			continue
		}
		newer[m.Roots[0]] = true
		*n++
		recent := m.Open() && time.Since(time.Unix(0, m.Started)) < 24*time.Hour
		if *n <= most || m.Active() || (recent && most > 0) {
			kept[m.ID] = true
		} else {
			drop = append(drop, m.ID)
			removed++
		}
	}
	for _, m := range all {
		if m.Kind != KindUndo {
			continue
		}
		undos++
		if undos > 1 && !kept[m.Target] {
			drop = append(drop, m.ID)
		}
	}
	for _, id := range drop {
		if err := s.Remove(id); err != nil {
			return removed, err
		}
	}
	stale, err := s.leftovers()
	if err != nil || (len(drop) == 0 && !stale) {
		return removed, err
	}
	return removed, s.Sweep()
}

// leftovers removes unfinished records of a killed undocmd.
func (s *Store) leftovers() (found bool, err error) {
	dirs, err := os.ReadDir(s.path("runs"))
	if err != nil {
		return false, err
	}
	have := map[string]bool{}
	for _, d := range dirs {
		have[d.Name()] = true
		if strings.HasPrefix(d.Name(), tmpPrefix) {
			found = true
			if err := os.RemoveAll(s.path("runs", d.Name())); err != nil {
				return found, err
			}
		}
	}
	// The snapshot with the highest ID may have been killed while copying.
	objs, err := os.ReadDir(s.path("objects"))
	if err != nil {
		return found, err
	}
	for _, d := range objs {
		id, err := strconv.Atoi(d.Name())
		if err == nil && !have[d.Name()] && !s.shared(id) {
			found = true
		}
	}
	return found, nil
}

// shared reports whether a sweep already looked at the objects of a removed
// record and kept some for later runs.
func (s *Store) shared(id int) bool {
	_, err := os.Stat(s.path("objects", strconv.Itoa(id), "shared"))
	return err == nil
}

// Sweep deletes objects that no record needs.
func (s *Store) Sweep() error {
	all, err := s.List()
	if err != nil {
		return err
	}
	used := map[string]bool{}
	live := map[string]bool{}
	for _, m := range all {
		live[strconv.Itoa(m.ID)] = true
		b, err := os.ReadFile(filepath.Join(s.runDir(m.ID), "refs"))
		if err != nil {
			return err
		}
		for _, id := range strings.Fields(string(b)) {
			used[id] = true
		}
	}
	dirs, err := os.ReadDir(s.path("objects"))
	if err != nil {
		return err
	}
	for _, d := range dirs {
		dir := s.path("objects", d.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		left := 0
		for _, f := range files {
			if used[d.Name()+"/"+f.Name()] {
				left++
			} else if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
				return err
			}
		}
		if left == 0 {
			if err := os.Remove(dir); err != nil {
				return err
			}
		} else if !live[d.Name()] {
			if err := os.WriteFile(filepath.Join(dir, "shared"), nil, 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

// Usage returns the apparent size of all saved objects.
func (s *Store) Usage() (total int64, err error) {
	err = filepath.WalkDir(s.path("objects"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		i, err := d.Info()
		if err == nil {
			total += i.Size()
		}
		return err
	})
	return total, err
}

// HashReader returns the content hash used in entries.
func HashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Hash returns the content hash of e, reading the saved object when needed.
func (s *Store) Hash(e *Entry) (string, error) {
	if e.Hash != "" || e.Object == "" {
		return e.Hash, nil
	}
	f, err := os.Open(s.Object(e.Object))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h, err := HashReader(f)
	if err == nil {
		e.Hash = h
	}
	return h, err
}

// Staged returns what e stages if it is an index of Git, reading the saved
// object when needed. Otherwise it is empty.
func (s *Store) Staged(e *Entry) string {
	if e == nil || e.Kind != fsx.File || e.Staged != "" || e.Object == "" || !gitindex.Is(string(e.Path)) {
		if e == nil {
			return ""
		}
		return e.Staged
	}
	f, err := os.Open(s.Object(e.Object))
	if err != nil {
		return ""
	}
	defer f.Close()
	e.Staged = gitindex.Digest(f)
	return e.Staged
}

// Same reports whether two states are the same apart from timestamps.
func (s *Store) Same(a, b *Entry) (bool, error) {
	if a == nil || b == nil {
		return a == b, nil
	}
	if a.Unreadable || b.Unreadable || a.Kind != b.Kind {
		return false, nil
	}
	switch a.Kind {
	case fsx.Link:
		return a.Target == b.Target, nil
	case fsx.Special:
		return true, nil
	case fsx.Dir:
		return a.Mode == b.Mode, nil
	}
	if a.Mode != b.Mode || a.Size != b.Size {
		return false, nil
	}
	ha, err := s.Hash(a)
	if err != nil {
		return false, err
	}
	hb, err := s.Hash(b)
	return err == nil && ha != "" && ha == hb, err
}

// Session is what is remembered about a session of an agent.
type Session struct {
	Prompt Raw         `json:"prompt,omitempty"`
	Told   map[int]int `json:"told,omitempty"`   // undos the agent knows about, and the run each one reverted
	Warned bool        `json:"warned,omitempty"` // this folder cannot be protected, and the user knows
}

func (s *Store) sessionFile(id string) string {
	h := sha256.Sum256([]byte(id))
	return s.path("sessions", hex.EncodeToString(h[:12]))
}

// LoadSession returns an empty session if nothing is known about it.
func (s *Store) LoadSession(id string) *Session {
	out := &Session{}
	if b, err := os.ReadFile(s.sessionFile(id)); err != nil || json.Unmarshal(b, out) != nil {
		out = &Session{}
	}
	if out.Told == nil {
		out.Told = map[int]int{}
	}
	return out
}

// ForgetSessions deletes everything known about sessions, such as prompts.
func (s *Store) ForgetSessions() error { return os.RemoveAll(s.path("sessions")) }

// SaveSession stores a session and forgets those not used for a month.
func (s *Store) SaveSession(id string, v *Session) error {
	dir := s.path("sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	old, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range old {
		if i, err := e.Info(); err == nil && time.Since(i.ModTime()) > 30*24*time.Hour {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return writeFile(s.sessionFile(id), func(w io.Writer) error { return json.NewEncoder(w).Encode(v) })
}
