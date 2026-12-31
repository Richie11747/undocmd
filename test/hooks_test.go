//go:build linux || darwin

package test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// claude plays Claude Code: it sends the same input to the same hooks.
type claude struct {
	*env
	session string
}

func (c *claude) hook(event string, more map[string]any) (string, int) {
	c.t.Helper()
	in := map[string]any{"session_id": c.session, "cwd": c.dir, "hook_event_name": event}
	for k, v := range more {
		in[k] = v
	}
	b, err := json.Marshal(in)
	if err != nil {
		c.t.Fatal(err)
	}
	e := *c.env
	e.stdin = string(b)
	return e.try("hook", "claude")
}

func (c *claude) must(event string, more map[string]any) string {
	c.t.Helper()
	out, code := c.hook(event, more)
	if code != 0 {
		c.t.Fatalf("%s ended with %d:\n%s", event, code, out)
	}
	return out
}

// turn is one prompt during which Claude uses a tool that runs do.
func (c *claude) turn(prompt string, do func()) string {
	c.t.Helper()
	c.must("UserPromptSubmit", map[string]any{"prompt": prompt})
	c.must("PreToolUse", map[string]any{"tool_name": "Bash"})
	do()
	return c.must("Stop", nil)
}

func newClaude(t *testing.T) *claude { return &claude{setup(t), "session-1"} }

func (e *env) remove(p string) {
	e.t.Helper()
	if err := os.RemoveAll(e.path(p)); err != nil {
		e.t.Fatal(err)
	}
}

func TestPrompts(t *testing.T) {
	c := newClaude(t)
	fill(c.env)
	start := tree(t, c.dir, true)
	out := c.turn("rename things", func() { c.write("a.txt", "one"); c.remove("src") })
	if !strings.Contains(out, `"systemMessage"`) || !strings.Contains(out, "undocmd undo 1") {
		t.Fatal(out)
	}
	middle := tree(t, c.dir, true)
	c.turn("add tests", func() { c.write("tests/a", "x"); c.write("a.txt", "two") })
	list := c.ok("list")
	for _, want := range []string{"claude: rename things", "claude: add tests", "done"} {
		if !strings.Contains(list, want) {
			t.Fatalf("no %q in:\n%s", want, list)
		}
	}
	if out := c.ok("undo", "--dry-run"); !strings.Contains(out, "add tests") {
		t.Fatal(out)
	}
	c.stdin = "" // --yes must not ask
	c.ok("undo", "--yes")
	same(t, "after undoing the second prompt", middle, tree(t, c.dir, true))
	c.ok("undo", "--yes")
	same(t, "after undoing the first prompt", start, tree(t, c.dir, true))
	c.ok("redo", "--yes")
	if c.read("a.txt") != "one" {
		t.Fatal("not redone")
	}
	c.ok("gc", "--keep", "0")
	if out := c.ok("list"); !strings.Contains(out, "No runs yet") {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Join(c.store, "sessions")); err == nil {
		t.Fatal("prompts are still there")
	}
}

func TestQuestionsCostNothing(t *testing.T) {
	c := newClaude(t)
	c.write("a", "1")
	c.must("UserPromptSubmit", map[string]any{"prompt": "what is this?"})
	c.must("PreToolUse", map[string]any{"tool_name": "Read"})
	if out := c.must("Stop", nil); out != "" {
		t.Fatal(out)
	}
	if n, _ := os.ReadDir(filepath.Join(c.store, "objects")); len(n) != 0 {
		t.Fatal("a snapshot was taken for a question")
	}
	// A command that changes nothing leaves no entry either, but its snapshot
	// makes the next one fast.
	c.turn("run the tests", func() {})
	c.turn("run them again", func() {})
	if out := c.ok("list"); !strings.Contains(out, "No runs yet") {
		t.Fatal(out)
	}
	if n, _ := os.ReadDir(filepath.Join(c.store, "runs")); len(n) != 1 {
		t.Fatalf("%d records are kept", len(n))
	}
	c.turn("edit", func() { c.write("a", "2") })
	c.ok("undo")
	if c.read("a") != "1" {
		t.Fatal("not undone")
	}
}

// TestNoSnapshotNoTool: the rule of "undocmd run" holds for tools as well.
func TestNoSnapshotNoTool(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	c := newClaude(t)
	c.write("secret", "x")
	os.Chmod(c.path("secret"), 0)
	c.must("UserPromptSubmit", map[string]any{"prompt": "go"})
	out, code := c.hook("PreToolUse", map[string]any{"tool_name": "Bash"})
	if code != 2 || !strings.Contains(out, "NOT run") || !strings.Contains(out, "secret") {
		t.Fatal(code, out)
	}
	if _, code := c.hook("PreToolUse", map[string]any{"tool_name": "Read"}); code != 0 {
		t.Fatal("reading is harmless")
	}
	// Garbage must not let a tool through either: with onFailure, any exit
	// code but 0 stops it.
	e := *c.env
	e.stdin = "{"
	if _, code := e.try("hook", "claude"); code == 0 {
		t.Fatal("accepted garbage")
	}
}

func TestToolsSideBySide(t *testing.T) {
	c := newClaude(t)
	many(c.env)
	c.must("UserPromptSubmit", map[string]any{"prompt": "go"})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, code := c.hook("PreToolUse", map[string]any{"tool_name": "Edit"}); code != 0 {
				t.Error(code, out)
			}
			// The snapshot has to be complete by now.
			if n, _ := filepath.Glob(filepath.Join(c.store, "runs", "*", "meta.json")); len(n) != 1 {
				t.Errorf("%d snapshots", len(n))
			}
		}()
	}
	wg.Wait()
}

// TestInterrupted: Esc leaves a prompt without a Stop.
func TestInterrupted(t *testing.T) {
	c := newClaude(t)
	c.write("a", "1")
	c.must("UserPromptSubmit", map[string]any{"prompt": "break it"})
	c.must("PreToolUse", map[string]any{"tool_name": "Bash"})
	c.write("a", "2")
	if out := c.ok("list"); !strings.Contains(out, "not finished") {
		t.Fatal(out)
	}
	if out := c.ok("diff"); !strings.Contains(out, "not finished") || !strings.Contains(out, "+2") {
		t.Fatal(out)
	}
	if out := c.ok("undo", "--yes"); !strings.Contains(out, "is not finished") || strings.Contains(out, "killed") {
		t.Fatal(out)
	}
	if c.read("a") != "1" {
		t.Fatal("not undone")
	}
	// It goes on after that: a new snapshot, and nothing of the old one lost.
	c.must("PreToolUse", map[string]any{"tool_name": "Bash"})
	c.write("a", "3")
	c.must("UserPromptSubmit", map[string]any{"prompt": "next"})
	c.must("PreToolUse", map[string]any{"tool_name": "Bash"})
	c.write("a", "4")
	c.must("Interrupt", nil)
	c.ok("undo", "--yes")
	if c.read("a") != "3" {
		t.Fatalf("a is %q", c.read("a"))
	}
	c.ok("undo", "--yes")
	if c.read("a") != "1" {
		t.Fatalf("a is %q", c.read("a"))
	}
}

// TestClaudeLearnsAboutUndo: it must not go on as if its edits were still there.
func TestClaudeLearnsAboutUndo(t *testing.T) {
	c := newClaude(t)
	c.write("a", "1")
	ask := func() string { return c.must("UserPromptSubmit", map[string]any{"prompt": "and now?"}) }
	c.turn("change a", func() { c.write("a", "2") })
	if out := ask(); out != "" {
		t.Fatal(out)
	}
	c.ok("undo", "--yes")
	out := ask()
	if !strings.Contains(out, "additionalContext") || !strings.Contains(out, "undocmd undo") || !strings.Contains(out, "change a") {
		t.Fatal(out)
	}
	if !json.Valid([]byte(out)) {
		t.Fatal("not JSON: " + out)
	}
	if out := ask(); out != "" {
		t.Fatal("told twice: " + out)
	}
	other := &claude{c.env, "session-2"}
	if out := other.must("UserPromptSubmit", map[string]any{"prompt": "hi"}); out != "" {
		t.Fatal("told somebody else: " + out)
	}
	c.ok("redo", "--yes")
	if out := ask(); !strings.Contains(out, "undocmd redo") {
		t.Fatal(out)
	}
	if out := ask(); out != "" {
		t.Fatal("told twice: " + out)
	}
	// Part of the files, and undone and brought back between two prompts.
	c.ok("undo", "--yes")
	c.ok("redo", "--yes")
	if out := ask(); out != "" {
		t.Fatal("nothing has changed: " + out)
	}
	c.ok("undo", "--yes", "--file", "a")
	if out := ask(); !strings.Contains(out, "undocmd undo") {
		t.Fatal(out)
	}
}

func TestBackgroundAgents(t *testing.T) {
	c := newClaude(t)
	c.write("a", "1")
	c.must("UserPromptSubmit", map[string]any{"prompt": "go"})
	c.must("PreToolUse", map[string]any{"tool_name": "Edit"})
	c.write("a", "2")
	c.must("Stop", map[string]any{"background_tasks": []any{map[string]any{"type": "subagent"}}})
	c.write("b", "by the subagent")
	out := c.must("Stop", map[string]any{"background_tasks": []any{map[string]any{"type": "shell"}}})
	if !strings.Contains(out, "1 added, 1 changed") {
		t.Fatal(out)
	}
}

// TestPromptsInsideRun: "undocmd run claude" with the hooks as well.
func TestPromptsInsideRun(t *testing.T) {
	c := newClaude(t)
	c.write("a", "1")
	say := func(event, more string) string {
		return `printf '%s' '{"session_id":"s","cwd":"'"$PWD"'","hook_event_name":"` + event + `"` + more + `}' | ` + binary + ` hook claude; `
	}
	c.sh(say("UserPromptSubmit", `,"prompt":"first"`) + say("PreToolUse", `,"tool_name":"Bash"`) + "echo 2 > a; " + say("Stop", "") +
		say("UserPromptSubmit", `,"prompt":"second"`) + say("PreToolUse", `,"tool_name":"Bash"`) + "echo 3 > a; " + say("Stop", "") +
		binary + " undo --yes; " + binary + " redo --yes; " + binary + " undo --yes; cat a > seen")
	if c.read("seen") != "2\n" {
		t.Fatalf("a prompt could not be undone during the run: %q", c.read("seen"))
	}
	c.ok("undo", "1")
	if c.read("a") != "1" {
		t.Fatal("the whole run could not be undone")
	}
}

func TestClaudeAtHome(t *testing.T) {
	c := newClaude(t)
	c.store = filepath.Join(c.dir, ".undocmd")
	c.must("UserPromptSubmit", map[string]any{"prompt": "go"})
	out := c.must("PreToolUse", map[string]any{"tool_name": "Bash"})
	if !strings.Contains(out, "NOT protected") {
		t.Fatal(out)
	}
	if out := c.must("PreToolUse", map[string]any{"tool_name": "Bash"}); out != "" {
		t.Fatal("said twice: " + out)
	}
	c.must("Stop", nil)
}

func TestWorktreeElsewhere(t *testing.T) {
	c := newClaude(t)
	c.write("a", "1")
	other := filepath.Join(c.base, "worktree")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", c.dir)
	c.must("UserPromptSubmit", map[string]any{"prompt": "go"})
	c.must("PreToolUse", map[string]any{"tool_name": "Bash", "cwd": other})
	c.write("a", "2")
	if err := os.WriteFile(filepath.Join(other, "b"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c.must("Stop", nil)
	c.ok("undo", "--yes")
	if _, err := os.Stat(filepath.Join(other, "b")); err == nil || c.read("a") != "1" {
		t.Fatal("both folders have to go back")
	}
}

func TestPromptLimit(t *testing.T) {
	c := newClaude(t)
	if err := os.MkdirAll(c.store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.store, "config.json"), []byte(`{"keep": 1, "keep_prompts": 3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c.write("a", "0")
	c.sh("echo run > r")
	for i := 1; i <= 6; i++ {
		c.turn("prompt "+strconv.Itoa(i), func() { c.write("a", strconv.Itoa(i)) })
	}
	out := c.ok("list")
	if strings.Contains(out, "prompt 3") || !strings.Contains(out, "prompt 4") || !strings.Contains(out, "sh -ec") {
		t.Fatalf("wrong records kept:\n%s", out)
	}
	for i := 5; i >= 3; i-- {
		c.ok("undo", "--yes")
		if c.read("a") != strconv.Itoa(i) {
			t.Fatalf("a is %s, not %d", c.read("a"), i)
		}
	}
}

func TestSetupClaude(t *testing.T) {
	e := setup(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PATH", "/usr/bin:/bin")
	file := filepath.Join(e.base, "home", ".claude", "settings.json")
	real := filepath.Join(e.base, "dotfiles.json")
	mine := "{\n  \"model\": \"opus\"\n}\n"
	if err := os.WriteFile(real, []byte(mine), 0o640); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(file), 0o755)
	if err := os.Symlink(real, file); err != nil {
		t.Fatal(err)
	}
	e.ok("setup", "claude")
	b, _ := os.ReadFile(real)
	if !json.Valid(b) || !strings.Contains(string(b), binary) || !strings.Contains(string(b), `"model": "opus"`) {
		t.Fatalf("%s", b)
	}
	if st, _ := os.Lstat(file); st.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the link was replaced")
	}
	if st, _ := os.Stat(real); st.Mode().Perm() != 0o640 {
		t.Fatal("the mode changed")
	}
	if out := e.ok("setup", "claude"); !strings.Contains(out, "Already") {
		t.Fatal(out)
	}
	e.ok("setup", "claude", "--remove")
	if b, _ := os.ReadFile(real); string(b) != mine {
		t.Fatalf("%s", b)
	}
	if _, code := e.try("setup"); code != 2 {
		t.Fatal(code)
	}
}

// TestKilledHook: killed at any point, the next hook has to cope.
func TestKilledHook(t *testing.T) {
	c := newClaude(t)
	c.write("a", "1")
	c.write("b", "1")
	c.must("UserPromptSubmit", map[string]any{"prompt": "go"})
	c.fault = "snapshot:1"
	if _, code := c.hook("PreToolUse", map[string]any{"tool_name": "Bash"}); code == 0 {
		t.Fatal("not killed")
	}
	c.fault = ""
	c.must("PreToolUse", map[string]any{"tool_name": "Bash"})
	c.write("a", "2")
	c.must("SessionEnd", nil)
	c.ok("undo", "--yes")
	if c.read("a") != "1" {
		t.Fatal("not undone")
	}
	if left, _ := filepath.Glob(filepath.Join(c.store, "*", ".tmp-*")); len(left) > 0 {
		t.Fatal(left)
	}
}
