//go:build linux || darwin

package snapshot

import (
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestIgnore(t *testing.T) {
	for _, c := range []struct {
		patterns string
		path     string
		dir      bool
		want     bool
	}{
		{"node_modules/", "node_modules", true, true},
		{"node_modules/", "a/b/node_modules", true, true},
		{"node_modules/", "node_modules", false, false},
		{"node_modules/\n!node_modules/", "node_modules", true, false},
		{"*.log", "a/b.log", false, true},
		{"/x.log", "a/x.log", false, false},
		{"/x.log", "x.log", false, true},
		{"a/*.txt", "a/b.txt", false, true},
		{"a/*.txt", "a/b/c.txt", false, false},
		{"a/**/z", "a/z", false, true},
		{"a/**/z", "a/b/c/z", false, true},
		{"**/foo", "x/foo", false, true},
		{"foo/**", "foo/a/b", false, true},
		{"foo/**", "foo", true, false},
		{"žl?tý *", "žltý kôň", false, false},
		{"žl[tT]ý *", "žltý kôň", false, true},
		{"file[!0-9]", "filex", false, true},
		{"file[!0-9]", "file1", false, false},
		{`\#keep`, "#keep", false, true},
		{"# comment\n\n", "# comment", false, false},
		{"a.c", "abc", false, false},
		{".next/cache/", ".next/cache", true, true},
	} {
		r, err := Compile(ParseIgnore([]byte(c.patterns)))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.Match(c.path, c.dir); got != c.want {
			t.Errorf("%q on %q: got %v", c.patterns, c.path, got)
		}
	}
}

// TestIgnoreLikeGit compares random patterns with what Git makes of them.
func TestIgnoreLikeGit(t *testing.T) {
	dir := t.TempDir()
	git := func(stdin string, args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-c", "core.ignoreCase=false", "-c", "core.quotePath=false"}, args...)...)
		c.Dir, c.Stdin = dir, strings.NewReader(stdin)
		c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := c.Output()
		if err != nil && c.ProcessState.ExitCode() != 1 { // 1: nothing is ignored
			t.Fatalf("git %q: %v", args, err)
		}
		return string(out)
	}
	git("", "init", "-q")
	os.Remove(filepath.Join(dir, ".git", "info", "exclude"))

	isDir := map[string]bool{}
	var paths []string
	var fill func(rel string, depth int)
	fill = func(rel string, depth int) {
		for _, n := range []string{"a", "b", "ab", "a.b", "#a", "a b", "a-b", "[a]", "1"} {
			p := filepath.Join(rel, n)
			folder := depth > 0 && (n == "a" || n == "b" || n == "a.b")
			var err error
			if folder {
				err = os.Mkdir(filepath.Join(dir, p), 0o755)
			} else {
				err = os.WriteFile(filepath.Join(dir, p), nil, 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			isDir[p] = folder
			paths = append(paths, p)
			if folder {
				fill(p, depth-1)
			}
		}
	}
	fill("", 3)
	input := strings.Join(paths, "\x00") + "\x00"

	seed := int64(1)
	n := 400
	if v, err := strconv.Atoi(os.Getenv("UNDOCMD_ROUNDS")); err == nil {
		n = v
	}
	parts := []string{"a", "a", "b", "b", "/", "/", "*", "**", "**/", "/**", "?", ".", "-", "1", "#", " ", "\\", "!",
		"[", "]", "[a]", "[!a]", "[^a]", "[a-c]", "[]a]", "[!]a]", "[[:alpha:]]", "[[:digit:]b]", "[+-9]", "[c-a]", "[\\]]", "[a-]", "[[:x:]]"}
	wrong := 0
	for ; seed <= int64(n) && wrong < 15; seed++ {
		r := rand.New(rand.NewSource(seed))
		var file strings.Builder
		for l := 1 + r.Intn(3); l > 0; l-- {
			if r.Intn(4) == 0 {
				file.WriteString("!")
			}
			for k := 1 + r.Intn(5); k > 0; k-- {
				file.WriteString(parts[r.Intn(len(parts))])
			}
			file.WriteString([]string{"\n", "\n", "\r\n", " \n", "\t\n"}[r.Intn(5)])
		}
		text := file.String()
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{}
		for _, p := range strings.Split(git(input, "check-ignore", "--no-index", "-z", "--stdin"), "\x00") {
			want[p] = true
		}
		rules, err := Compile(ParseIgnore([]byte(text)))
		if err != nil {
			t.Errorf("seed %d: %q: %v", seed, text, err)
			wrong++
			continue
		}
		for _, p := range paths {
			got := rules.Match(p, isDir[p])
			for up := filepath.Dir(p); up != "."; up = filepath.Dir(up) {
				got = got || rules.Match(up, true)
			}
			if got != want[p] {
				t.Errorf("seed %d: %q on %q: got %v, Git says %v", seed, text, p, got, want[p])
				wrong++
				break
			}
		}
	}
}
