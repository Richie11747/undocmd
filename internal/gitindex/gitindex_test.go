package gitindex

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDigest lets the real Git write the index in every format.
func TestDigest(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		for _, version := range []string{"2", "3", "4"} {
			for _, extra := range []string{"", "index.skipHash=true", "core.untrackedCache=true"} {
				if format == "sha256" && strings.HasPrefix(extra, "index.skipHash") {
					continue // cannot be told apart, see Digest
				}
				t.Run(format+" v"+version+" "+extra, func(t *testing.T) { digests(t, format, version, extra) })
			}
		}
	}
}

func digests(t *testing.T, format, version, extra string) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if extra != "" {
			args = append([]string{"-c", extra}, args...)
		}
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func() ([]byte, string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		d := Digest(bytes.NewReader(b))
		if d == "" {
			t.Fatal("cannot read an index written by Git")
		}
		return b, d
	}

	git("init", "-q", "--object-format="+format)
	for _, n := range []string{"a", "b", "dir/one", "dir/two", "dir/" + strings.Repeat("long", 60), "žltý kôň"} {
		write(n, n)
	}
	git("add", ".")
	git("commit", "-qm", "1")
	write("later", "x")
	if version != "2" {
		git("add", "-N", "later") // needs the longer flags of version 3
	}
	git("update-index", "--index-version", version)
	raw, was := read()

	// Only the times change.
	soon := time.Now().Add(-time.Hour)
	for _, n := range []string{"a", "dir/one"} {
		if err := os.Chtimes(filepath.Join(dir, n), soon, soon); err != nil {
			t.Fatal(err)
		}
	}
	git("status")
	raw2, now := read()
	if bytes.Equal(raw, raw2) {
		t.Fatal("git status did not rewrite the index, so this tests nothing")
	}
	if was != now {
		t.Error("git status alone changed the digest")
	}

	seen := map[string]string{now: "the start"}
	for _, step := range []struct {
		name string
		do   func()
	}{
		{"staging an edit", func() { write("a", "new"); git("add", "a") }},
		{"staging a new file", func() { write("c", "c"); git("add", "c") }},
		{"unstaging a file", func() { git("rm", "-q", "--cached", "b") }},
		{"a mode", func() { git("update-index", "--chmod=+x", "a") }},
		{"assume-unchanged", func() { git("update-index", "--assume-unchanged", "dir/two") }},
	} {
		step.do()
		_, d := read()
		if before, ok := seen[d]; ok {
			t.Errorf("%s has the same digest as %s", step.name, before)
		}
		seen[d] = step.name
	}

	raw, _ = read()
	for i := range raw {
		Digest(bytes.NewReader(raw[:i])) // must not panic
		digest(raw[:max(i, 12)], 20)
		digest(raw[:max(i, 12)], 32)
	}
}

func FuzzDigest(f *testing.F) {
	f.Add([]byte("DIRC\x00\x00\x00\x02\x00\x00\x00\x01"), true)
	f.Add([]byte("DIRC\x00\x00\x00\x04\x00\x00\x00\x02"+strings.Repeat("\x00", 200)), false)
	f.Fuzz(func(t *testing.T, b []byte, long bool) {
		if len(b) < 12 {
			return
		}
		oid := 20
		if long {
			oid = 32
		}
		digest(b, oid)
	})
}

func TestIs(t *testing.T) {
	for p, want := range map[string]bool{
		".git/index": true, "sub/.git/index": true, ".git/modules/x/index": true, ".git/worktrees/x/index": true,
		"index": false, "src/index": false, ".git/index.lock": false, "x.git/index": false,
	} {
		if Is(p) != want {
			t.Errorf("Is(%q) = %v", p, !want)
		}
	}
}
