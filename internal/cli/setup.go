//go:build linux || darwin

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// claudeEvents are the hooks of Claude Code that undocmd needs. Older versions
// complain about events they do not know, so since says when they came.
var claudeEvents = []struct {
	name    string
	since   int // patch level of 2.1
	timeout int // seconds
}{
	{"UserPromptSubmit", 0, 600},
	{"PreToolUse", 0, 600},
	{"PreSkillShellCommand", 332, 600},
	{"Stop", 0, 600},
	{"StopFailure", 0, 600},
	{"Interrupt", 335, 600},
	{"SessionEnd", 0, 60},
}

func setupCmd(args []string) error {
	remove := false
	var agent string
	for _, a := range args {
		switch {
		case a == "--remove":
			remove = true
		case agent == "" && !strings.HasPrefix(a, "-"):
			agent = a
		default:
			return usageError(fmt.Sprintf("unexpected argument %q; see undocmd help", a))
		}
	}
	if agent != "claude" {
		return usageError("use: undocmd setup claude [--remove]")
	}
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(home, ".claude")
	}
	file := filepath.Join(dir, "settings.json")
	// The file may be a link into a folder with dotfiles. Keep it a link.
	if real, err := filepath.EvalSymlinks(file); err == nil {
		file = real
	}
	mode := fs.FileMode(0o600)
	old, err := os.ReadFile(file)
	if err == nil {
		var st fs.FileInfo
		if st, err = os.Stat(file); err == nil {
			mode = st.Mode().Perm()
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
		if remove {
			fmt.Println("Nothing to remove.")
			return nil
		}
	}
	if err != nil {
		return err
	}
	self, err := exec.LookPath(os.Args[0])
	if err == nil {
		// Not the target of a link: Homebrew's moves with every version.
		self, err = filepath.Abs(self)
	}
	if err != nil {
		return err
	}
	if remove {
		self = ""
	}
	now, err := editSettings(old, self, claudeVersion())
	if err != nil {
		return fmt.Errorf("%s: %w; nothing was changed", show(file), err)
	}
	if bytes.Equal(old, now) {
		if remove {
			fmt.Println("Nothing to remove.")
		} else {
			fmt.Println("Already set up.")
		}
		return nil
	}
	if err := replaceFile(file, now, mode); err != nil {
		return err
	}
	if remove {
		fmt.Printf("Removed the hooks from %s. Snapshots stay until undocmd gc.\n", show(file))
		return nil
	}
	fmt.Printf(`Added hooks to %s.

From now on, undocmd saves the project folder before Claude Code changes
anything, once per prompt. That includes shell commands and subagents.

  undocmd list    your prompts and what each one changed
  undocmd diff    what the last one changed
  undocmd undo    take the last one back; repeat to go further back

Inside Claude Code, type: ! undocmd undo --yes
To turn it off: undocmd setup claude --remove
`, show(file))
	return nil
}

func replaceFile(file string, b []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(file), ".undocmd-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), file)
	}
	return err
}

// claudeVersion returns the patch level of Claude Code 2.1, or a high number if
// it is newer or cannot be found out.
func claudeVersion() int {
	const newest = 1 << 30
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "claude", "--version").Output()
	if err != nil {
		return newest
	}
	var major, minor, patch int
	if n, _ := fmt.Sscanf(string(out), "%d.%d.%d", &major, &minor, &patch); n != 3 {
		return newest
	}
	switch {
	case major < 2 || (major == 2 && minor < 1):
		return 0
	case major == 2 && minor == 1:
		return patch
	}
	return newest
}

// hookCommand is run by a shell. If undocmd is uninstalled, Claude Code has to
// go on working, but not without a word.
func hookCommand(self, event string) string {
	q := "'" + strings.ReplaceAll(self, "'", `'\''`) + "'"
	gone := "true"
	if event == "UserPromptSubmit" {
		gone = `echo '{"systemMessage":"undocmd: NOT protected, because undocmd is no longer installed. ` +
			`Install it again, or delete its hooks from the settings."}'`
	}
	return fmt.Sprintf("if [ -x %s ]; then exec %s hook claude; else %s; fi", q, q, gone)
}

func ours(command string) bool {
	return strings.Contains(command, "undocmd") && strings.Contains(command, " hook claude")
}

// member is one entry of a JSON object. Decoding into a map would lose the
// order in which the user wrote the settings.
type member struct {
	key string
	val json.RawMessage
}

func members(b []byte) ([]member, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil {
		return nil, err
	} else if t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var out []member
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return nil, err
		}
		m := member{key: k.(string)}
		if err := dec.Decode(&m.val); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func object(list []member) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range list {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(text(m.key))
		b.WriteByte(':')
		b.Write(m.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func array(list []json.RawMessage) json.RawMessage {
	return append(append([]byte{'['}, bytes.Join(raws(list), []byte{','})...), ']')
}

func raws(list []json.RawMessage) [][]byte {
	out := make([][]byte, len(list))
	for i := range list {
		out[i] = list[i]
	}
	return out
}

// text encodes a string without turning < and > into \u003c and \u003e.
func text(s string) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return bytes.TrimSpace(b.Bytes())
}

// editSettings removes the hooks of undocmd from settings.json, and adds new
// ones that start self unless that is empty. Everything else stays.
func editSettings(old []byte, self string, version int) ([]byte, error) {
	if len(bytes.TrimSpace(old)) == 0 {
		old = []byte("{}")
	}
	if !json.Valid(old) {
		return nil, errors.New("this is not valid JSON")
	}
	top, err := members(old)
	if err != nil {
		return nil, err
	}
	at := -1
	var events []member
	for i, m := range top {
		if m.key == "hooks" {
			at = i
			if events, err = members(m.val); err != nil {
				return nil, fmt.Errorf("hooks: %w", err)
			}
		}
	}
	found := false
	var kept []member
	for _, e := range events {
		groups, had, err := withoutOurs(e.val)
		if err != nil {
			return nil, fmt.Errorf("hooks.%s: %w", e.key, err)
		}
		found = found || had
		if !had {
			kept = append(kept, e)
		} else if len(groups) > 0 {
			kept = append(kept, member{e.key, array(groups)})
		}
	}
	if self == "" && !found {
		return old, nil
	}
	events = kept
	if self != "" {
		for _, c := range claudeEvents {
			if version < c.since {
				continue
			}
			h := []member{{"type", text("command")}, {"command", text(hookCommand(self, c.name))},
				{"timeout", json.RawMessage(fmt.Sprint(c.timeout))}}
			if strings.HasPrefix(c.name, "Pre") {
				// No snapshot, no run: also when undocmd crashes or takes too long.
				h = append(h, member{"onFailure", text("block")})
			}
			group := object([]member{{"hooks", array([]json.RawMessage{object(h)})}})
			add := true
			for i := range events {
				if events[i].key != c.name {
					continue
				}
				var groups []json.RawMessage
				if err := json.Unmarshal(events[i].val, &groups); err != nil {
					return nil, err
				}
				events[i].val, add = array(append(groups, group)), false
			}
			if add {
				events = append(events, member{c.name, array([]json.RawMessage{group})})
			}
		}
	}
	switch {
	case at < 0:
		top = append(top, member{"hooks", object(events)})
	case len(events) == 0:
		top = append(top[:at], top[at+1:]...)
	default:
		top[at].val = object(events)
	}
	var b bytes.Buffer
	if err := json.Indent(&b, object(top), "", "  "); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// withoutOurs returns the groups of one event without the hooks of undocmd.
func withoutOurs(val json.RawMessage) (out []json.RawMessage, found bool, err error) {
	var groups []json.RawMessage
	if err := json.Unmarshal(val, &groups); err != nil {
		return nil, false, err
	}
	for _, g := range groups {
		fields, err := members(g)
		if err != nil {
			return nil, false, err
		}
		had, left := false, 0
		for i, f := range fields {
			if f.key != "hooks" {
				continue
			}
			var all, keep []json.RawMessage
			if err := json.Unmarshal(f.val, &all); err != nil {
				return nil, false, err
			}
			for _, h := range all {
				var c struct {
					Command string `json:"command"`
				}
				if json.Unmarshal(h, &c) == nil && ours(c.Command) {
					had = true
				} else {
					keep = append(keep, h)
				}
			}
			left += len(keep)
			fields[i].val = array(keep)
		}
		switch {
		case !had:
			out = append(out, g)
		case left > 0:
			out = append(out, object(fields))
		}
		found = found || had
	}
	return out, found, nil
}
