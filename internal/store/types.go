//go:build linux || darwin

package store

import (
	"encoding/base64"
	"strings"
	"unicode/utf8"
)

// Raw is a file name or argument. Such strings may hold any bytes, which plain
// JSON would silently damage, so anything unusual is stored as base64.
type Raw string

const rawPrefix = "b64:"

// MarshalText implements encoding.TextMarshaler.
func (r Raw) MarshalText() ([]byte, error) {
	s := string(r)
	if utf8.ValidString(s) && !strings.HasPrefix(s, rawPrefix) {
		return []byte(s), nil
	}
	return []byte(rawPrefix + base64.StdEncoding.EncodeToString([]byte(s))), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (r *Raw) UnmarshalText(b []byte) error {
	s := string(b)
	if enc, ok := strings.CutPrefix(s, rawPrefix); ok {
		dec, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			return err
		}
		s = string(dec)
	}
	*r = Raw(s)
	return nil
}

// Entry describes one path in a watched folder.
type Entry struct {
	Root   int    `json:"r,omitempty"`
	Path   Raw    `json:"p"`
	Kind   string `json:"k"`
	Mode   uint32 `json:"m"`
	Size   int64  `json:"s,omitempty"`
	Mtime  int64  `json:"t"`
	Ctime  int64  `json:"c,omitempty"`
	Dev    uint64 `json:"d,omitempty"`
	Ino    uint64 `json:"i,omitempty"`
	Target Raw    `json:"l,omitempty"` // symlink target
	Object string `json:"o,omitempty"` // saved content
	Hash   string `json:"h,omitempty"` // sha256 of the content
	Staged string `json:"g,omitempty"` // for .git/index: see package gitindex
	// Unreadable marks a folder or file undocmd was not allowed to read.
	Unreadable bool `json:"u,omitempty"`
}

// Key identifies a path across all watched folders of a run.
type Key struct {
	Root int
	Path string
}

// Key returns the key of e.
func (e *Entry) Key() Key { return Key{e.Root, string(e.Path)} }

// Change is one path that differs between two states. nil means "absent".
type Change struct {
	Root   int    `json:"r,omitempty"`
	Path   Raw    `json:"p"`
	Before *Entry `json:"b,omitempty"`
	After  *Entry `json:"a,omitempty"`
}

// Key returns the key of c.
func (c *Change) Key() Key { return Key{c.Root, string(c.Path)} }

// Skipped is a path that is not protected.
type Skipped struct {
	Root   int    `json:"r,omitempty"`
	Path   Raw    `json:"p"`
	Reason string `json:"why"`
}

// Record kinds and states.
const (
	KindRun  = "run"
	KindUndo = "undo"

	StatusRunning  = "running"  // run: the command has not been seen to finish
	StatusDone     = "done"     // run finished, or undo completely applied
	StatusApplying = "applying" // undo or redo in progress
)

// Meta describes a run or an undo.
type Meta struct {
	ID         int        `json:"id"`
	Kind       string     `json:"kind"`
	Target     int        `json:"target,omitempty"` // undo: the run it reverted
	Partial    bool       `json:"partial,omitempty"`
	Status     string     `json:"status"`
	Undone     bool       `json:"undone,omitempty"`
	Fix        Raw        `json:"fix,omitempty"` // undo: the command that "undocmd fix" made work again
	Roots      []Raw      `json:"roots"`
	Ignore     [][]string `json:"ignore,omitempty"`
	Args       []Raw      `json:"args,omitempty"`
	Dir        Raw        `json:"dir,omitempty"`
	Agent      string     `json:"agent,omitempty"`   // set when an agent's hook recorded this; Args is the prompt
	Session    string     `json:"session,omitempty"` // agent: its session
	Parent     int        `json:"parent,omitempty"`  // agent: the "undocmd run" around it
	Empty      bool       `json:"empty,omitempty"`   // agent: nothing changed, kept only so the next snapshot is fast
	Opened     []Entry    `json:"opened,omitempty"`  // undo: folders made writable for a moment
	Started    int64      `json:"started"`
	Ended      int64      `json:"ended,omitempty"`
	Exit       int        `json:"exit"`
	PID        int        `json:"pid,omitempty"`
	PIDStart   string     `json:"pid_start,omitempty"`
	ChildPID   int        `json:"child_pid,omitempty"`
	ChildStart string     `json:"child_start,omitempty"`
	Files      int        `json:"files,omitempty"`
	Added      int        `json:"added,omitempty"`
	Modified   int        `json:"modified,omitempty"`
	Deleted    int        `json:"deleted,omitempty"`
}

// Open reports whether an agent may still be working on this prompt. There is
// no way to know for sure: a crashed agent never says that it stopped.
func (m *Meta) Open() bool { return m.Agent != "" && m.Status == StatusRunning }

// Active reports whether the command or its undocmd is still running.
func (m *Meta) Active() bool {
	return m.Kind == KindRun && m.Status == StatusRunning &&
		(alive(m.PID, m.PIDStart) || alive(m.ChildPID, m.ChildStart))
}
