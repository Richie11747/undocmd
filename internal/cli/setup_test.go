//go:build linux || darwin

package cli

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	const new = 1 << 30
	edit := func(old, self string, version int) string {
		t.Helper()
		b, err := editSettings([]byte(old), self, version)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	mine := `{
  "model": "opus",
  "zeta": 1.50,
  "env": {
    "B": "<&>",
    "A": "2"
  },
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "say 'done' > /dev/null"
          }
        ]
      }
    ]
  },
  "last": []
}
`
	on := edit(mine, "/opt/it's here/undocmd", new)
	for _, want := range []string{`"zeta": 1.50`, `"B": "<&>"`, `say 'done' > /dev/null`, `"onFailure": "block"`, `"Interrupt"`} {
		if !strings.Contains(on, want) {
			t.Errorf("no %s in:\n%s", want, on)
		}
	}
	if again := edit(on, "/opt/it's here/undocmd", new); again != on {
		t.Error("a second setup changed something")
	}
	if moved := edit(on, "/new/undocmd", new); strings.Contains(moved, "/opt/") || strings.Count(moved, "hook claude") != len(claudeEvents) {
		t.Errorf("the old hooks are still there:\n%s", moved)
	}
	if off := edit(on, "", new); off != mine {
		t.Errorf("not the same after remove:\n%s", off)
	}
	if off := edit(mine, "", new); off != mine {
		t.Error("remove changed settings without our hooks")
	}
	if off := edit(edit("", "/x/undocmd", new), "", new); off != "{}\n" {
		t.Errorf("%q", off)
	}
	if old := edit("{}", "/x/undocmd", 300); strings.Contains(old, "Interrupt") || strings.Contains(old, "PreSkill") {
		t.Error("an old Claude Code would complain about these events")
	}
	for _, bad := range []string{"{", "[]", `{"hooks": []}`, `{"hooks": {"Stop": 1}}`, "{} // comment"} {
		if out, err := editSettings([]byte(bad), "/x/undocmd", new); err == nil {
			t.Errorf("accepted %s: %s", bad, out)
		}
	}
}

// TestHookCommand runs what is written into the settings in a real shell.
func TestHookCommand(t *testing.T) {
	for _, event := range []string{"UserPromptSubmit", "PreToolUse"} {
		out, err := exec.Command("sh", "-c", hookCommand("/not/here/it's/undocmd", event)).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", event, err, out)
		}
		if event == "PreToolUse" {
			if len(out) != 0 {
				t.Errorf("%s", out)
			}
			continue
		}
		var o hookOutput
		if err := json.Unmarshal(out, &o); err != nil || !strings.Contains(o.Message, "NOT protected") {
			t.Errorf("%v %s", err, out)
		}
	}
	if !ours(hookCommand("/usr/bin/undocmd", "Stop")) || ours("undocmd list") {
		t.Error("ours")
	}
}

func TestPromptText(t *testing.T) {
	for in, want := range map[string]string{
		"fix\n  the bug ": "fix the bug",
		"<ide_opened_file>The user opened a.go</ide_opened_file>\nfix it": "fix it",
		"<a href=x>one</a><b>two</b> three":                               "three",
		"<div> is broken":                                                 "<div> is broken",
		"<":                                                               "<", "": "",
		"<x>only a note</x>":     "",
		strings.Repeat("ž", 300): strings.Repeat("ž", 200),
	} {
		if got := promptText(in); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}
