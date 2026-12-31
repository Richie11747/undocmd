//go:build linux || darwin

// Package test runs the real undocmd binary. Everything happens in temporary
// folders: each test gets its own project, HOME and storage.
package test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "undocmd-bin-")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "undocmd")
	args := []string{"build", "-tags", "undocmdtest", "-o", binary}
	if os.Getenv("UNDOCMD_RACE") != "" {
		args = append(args, "-race")
	}
	out, err := exec.Command("go", append(args, "../cmd/undocmd")...).CombinedOutput()
	if err != nil {
		fmt.Println(string(out))
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t                *testing.T
	base, dir, store string
	fault            string
	stdin            string
}

// mustBeTemp is the safety catch: no test may ever touch real files.
func mustBeTemp(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{os.TempDir(), os.Getenv("UNDOCMD_SMALLFS")} {
		if ok == "" {
			continue
		}
		if ok, err = filepath.EvalSymlinks(ok); err != nil {
			t.Fatal(err)
		}
		if ok != "/" && strings.HasPrefix(real, ok+"/") {
			return real
		}
	}
	t.Fatalf("refusing to test in %s: it is not a temporary folder", real)
	return ""
}

func setup(t *testing.T) *env {
	t.Helper()
	return setupIn(t, t.TempDir(), t.TempDir())
}

func setupIn(t *testing.T, base, storeBase string) *env {
	t.Helper()
	base, storeBase = mustBeTemp(t, base), mustBeTemp(t, storeBase)
	e := &env{t: t, base: base, dir: filepath.Join(base, "project"), store: filepath.Join(storeBase, "store"), stdin: "y\n"}
	for _, d := range []string{e.dir, filepath.Join(base, "home")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		// Let the test framework delete folders that tests made read-only.
		filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	return e
}

func (e *env) cmd(args ...string) *exec.Cmd {
	c := exec.Command(binary, args...)
	c.Dir = e.dir
	c.Env = append(os.Environ(), "HOME="+filepath.Join(e.base, "home"), "UNDOCMD_HOME="+e.store,
		"PWD="+e.dir, "UNDOCMD_FAULT="+e.fault, "NO_COLOR=1", "GORACE=atexit_sleep_ms=0 halt_on_error=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
		// After a commit, Git tidies up in the background and touches .git/objects.
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false")
	c.Stdin = strings.NewReader(e.stdin)
	return c
}

func (e *env) try(args ...string) (string, int) {
	e.t.Helper()
	c := e.cmd(args...)
	if _, err := os.Stat(e.dir); err != nil {
		c.Dir = e.base
	}
	out, err := c.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		e.t.Fatal(err)
	}
	return string(out), c.ProcessState.ExitCode()
}

func (e *env) ok(args ...string) string {
	e.t.Helper()
	out, code := e.try(args...)
	if code != 0 {
		e.t.Fatalf("undocmd %q ended with %d:\n%s", args, code, out)
	}
	return out
}

func (e *env) sh(script string) string {
	e.t.Helper()
	return e.ok("run", "--", "sh", "-ec", script)
}

func (e *env) path(p string) string { return filepath.Join(e.dir, p) }

func (e *env) write(p, content string) {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Dir(e.path(p)), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.path(p), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) read(p string) string {
	e.t.Helper()
	b, err := os.ReadFile(e.path(p))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

// tree describes everything undo has to bring back.
func tree(t *testing.T, dir string, dirTimes bool) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		i, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		s := i.Mode().String()
		switch {
		case i.Mode()&fs.ModeSymlink != 0:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			s = "link " + l
		case i.IsDir():
			if dirTimes {
				s += " " + i.ModTime().UTC().String()
			}
		case i.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s += fmt.Sprintf(" %x %s", sha256.Sum256(b), i.ModTime().UTC())
		}
		out[rel] = s
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func same(t *testing.T, what string, want, got map[string]string) {
	t.Helper()
	var bad []string
	for p, w := range want {
		if g, ok := got[p]; !ok {
			bad = append(bad, fmt.Sprintf("missing %q", p))
		} else if g != w {
			bad = append(bad, fmt.Sprintf("%q\n     is %s\n should %s", p, g, w))
		}
	}
	for p := range got {
		if _, ok := want[p]; !ok {
			bad = append(bad, fmt.Sprintf("unexpected %q", p))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		t.Fatalf("%s:\n  %s", what, strings.Join(bad, "\n  "))
	}
}

// roundTrip runs a script, undoes it, redoes it and undoes it again.
func roundTrip(t *testing.T, e *env, script string) {
	t.Helper()
	before := tree(t, e.dir, true)
	e.sh(script)
	after := tree(t, e.dir, false)
	e.ok("undo")
	same(t, "after undo", before, tree(t, e.dir, true))
	e.ok("redo")
	same(t, "after redo", after, tree(t, e.dir, false))
	e.ok("undo")
	same(t, "after the second undo", before, tree(t, e.dir, true))
}

func fill(e *env) {
	e.write("a.txt", "one\ntwo\nthree\n")
	e.write(".env", "SECRET=hunter2\n")
	e.write("src/main.go", "package main\n")
	e.write("src/deep/er/x.txt", "x")
	e.write("žltý kôň/ľúbi mäkčene.txt", "áno\n")
	e.write("new\nline and \"quotes\"", "odd")
	e.write("bin.dat", string([]byte{0, 1, 2, 255, 254, 0}))
	os.MkdirAll(e.path("empty/inner"), 0o755)
	os.Chmod(e.path("src/main.go"), 0o755)
	os.Chmod(e.path(".env"), 0o600)
	os.Symlink("a.txt", e.path("link"))
	os.Symlink("/nowhere/at all", e.path("dangling"))
	old := time.Date(2020, 1, 2, 3, 4, 5, 678900000, time.UTC)
	os.Chtimes(e.path("a.txt"), old, old)
	os.Chtimes(e.path("empty"), old, old)
}

func TestRoundTrips(t *testing.T) {
	for name, script := range map[string]string{
		"edit":           `echo more >> a.txt; printf '\0\1' > bin.dat`,
		"create":         `echo n > new.txt; mkdir -p d/e/f; echo n > d/e/n.txt; ln -s a.txt l2`,
		"delete":         `rm a.txt .env; rm -r src empty`,
		"rename":         `mv a.txt b.txt; mv src lib; mv "žltý kôň" "čierny kôň"`,
		"rename case":    `mv src tmp; mv tmp SRC; mv a.txt t; mv t A.TXT`,
		"everything":     `rm -rf ./* ./.[!.]*`,
		"chmod":          `chmod 600 a.txt; chmod 700 src; chmod 000 .env`,
		"locked folder":  `echo x > src/new; chmod 555 src`,
		"hidden folder":  `echo x > src/new; chmod 000 src`,
		"touch":          `touch a.txt`,
		"same size":      `printf 'ONE\ntwo\nthree\n' > a.txt`,
		"file to folder": `rm a.txt; mkdir a.txt; echo x > a.txt/x; mkdir a.txt/y`,
		"folder to file": `rm -r src; echo x > src`,
		"folder to link": `mv src real; ln -s real src`,
		"file to link":   `rm a.txt; ln -s .env a.txt`,
		"link to file":   `rm link; echo x > link; ln -sfn elsewhere dangling`,
		"atomic replace": `echo x > t; mv t a.txt`,
		"keep mtime":     `cp -p a.txt ref; printf 'ONE\ntwo\nthree\n' > a.txt; touch -r ref a.txt; rm ref`,
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			fill(e)
			if strings.Contains(script, "chmod 000 src") || strings.Contains(script, "chmod 000 .env") {
				if os.Geteuid() == 0 {
					t.Skip("root can read everything")
				}
				// The test itself cannot read the result, so check undo only.
				before := tree(t, e.dir, true)
				e.sh(script)
				e.ok("undo")
				same(t, "after undo", before, tree(t, e.dir, true))
				return
			}
			roundTrip(t, e, script)
		})
	}
}

func TestWholeProjectFolderDeleted(t *testing.T) {
	e := setup(t)
	fill(e)
	before := tree(t, e.dir, true)
	e.sh(`cd ..; rm -rf project`)
	out, code := e.try("undo", "1")
	if code != 0 {
		t.Fatal(out)
	}
	same(t, "after undo", before, tree(t, e.dir, true))
}

func TestGitWork(t *testing.T) {
	e := setup(t)
	git := func(args ...string) {
		t.Helper()
		c := e.cmd()
		c.Path, c.Args = "", append([]string{"git"}, args...)
		c.Path, _ = exec.LookPath("git")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	e.write("kept.txt", "committed\n")
	e.write(".gitignore", ".env\n*.local\n")
	git("add", ".")
	git("commit", "-qm", "first")
	e.write("kept.txt", "committed\nnot committed\n")
	e.write("untracked.txt", "new\n")
	e.write(".env", "KEY=1\n")
	e.write("notes.local", "mine\n")
	roundTrip(t, e, `git reset -q --hard; git clean -qfdx; git commit -q --allow-empty -m gone; git branch other`)
	git("fsck", "--strict")
	if e.read(".env") != "KEY=1\n" || e.read("kept.txt") != "committed\nnot committed\n" {
		t.Fatal("uncommitted work was not restored")
	}
}

// TestGitStatusIsNoConflict: Git rewrites its index even when it only looks at
// the files. That must block neither undo nor redo.
func TestGitStatusIsNoConflict(t *testing.T) {
	e := setup(t)
	git := func(args ...string) {
		t.Helper()
		c := e.cmd()
		c.Path, c.Args = "", append([]string{"git"}, args...)
		c.Path, c.Err = exec.LookPath("git")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, out)
		}
	}
	// look is a git status that finds times it has not seen before.
	look := func() {
		t.Helper()
		was := e.read(".git/index")
		c := time.Now().Add(-time.Duration(1+len(was)%7) * time.Hour)
		if err := os.Chtimes(e.path("untouched"), c, c); err != nil {
			t.Fatal(err)
		}
		git("status")
		if e.read(".git/index") == was {
			t.Fatal("git status did not rewrite the index, so this tests nothing")
		}
	}
	git("init", "-q")
	e.write("a", "1\n")
	e.write("untouched", "1\n")
	git("add", ".")
	git("commit", "-qm", "1")
	staged := func() string {
		t.Helper()
		c := e.cmd()
		c.Path, c.Args = "", []string{"git", "ls-files", "--stage"}
		c.Path, c.Err = exec.LookPath("git")
		out, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	first := staged()
	e.sh("echo 2 >> a; git add a; echo b > b; git add b")
	second := staged()
	look()
	e.ok("undo")
	if e.read("a") != "1\n" || staged() != first {
		t.Fatal("undo did not bring the staged files back")
	}
	look()
	e.ok("redo")
	if e.read("a") != "1\n2\n" || staged() != second {
		t.Fatal("redo did not bring the staged files back")
	}

	// Staging something is an edit like any other.
	e.write("mine", "x")
	git("add", "mine")
	out, code := e.try("undo")
	if code != 1 || !strings.Contains(out, "CONFLICT .git/index") {
		t.Fatalf("staged work would be lost, code %d:\n%s", code, out)
	}
}

// TestKilledUndoThenGitStatus: finishing a killed undo, and going all the way
// back after it, also works after Git refreshed its index.
func TestKilledUndoThenGitStatus(t *testing.T) {
	for n := 1; ; n++ {
		e := setup(t)
		git := func(script string) string {
			t.Helper()
			c := e.cmd()
			c.Path, c.Args = "/bin/sh", []string{"sh", "-ec", script}
			out, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", script, err, out)
			}
			return string(out)
		}
		git("git init -q; echo 1 > a; echo 1 > z; git add .; git commit -qm 1")
		first := git("git ls-files --stage; cat a z")
		e.sh("echo 2 >> a; echo 2 >> z; git add .")
		second := git("git ls-files --stage; cat a z")
		e.fault = "apply:" + strconv.Itoa(n)
		if !e.killed("undo") {
			if n < 4 {
				t.Fatal("undo was never killed")
			}
			return
		}
		e.fault = ""
		git("touch -t 202001010101 a; git status")
		git("touch -t 202001010102 a; git status")
		e.ok("undo")
		if got := git("git ls-files --stage; cat a z"); got != first {
			t.Fatalf("step %d: undo gave\n%s\nwant\n%s", n, got, first)
		}
		git("touch -t 202001010103 a; git status")
		e.ok("undo", "1", "--dry-run")
		git("touch -t 202001010104 z; git status")
		e.ok("redo")
		if got := git("git ls-files --stage; cat a z"); got != second {
			t.Fatalf("step %d: redo gave\n%s\nwant\n%s", n, got, second)
		}
	}
}

// TestKilledUndoThenTouch: redo still knows the content of a file that a killed
// undo had put back, even if the time of that file changed before the end.
func TestKilledUndoThenTouch(t *testing.T) {
	for n := 1; n <= 3; n++ {
		e := setup(t)
		for _, f := range []string{"a", "b", "c"} {
			e.write(f, "old")
		}
		e.sh("for f in a b c; do echo new > $f; done")
		want := tree(t, e.dir, false)
		e.fault = "apply:" + strconv.Itoa(n)
		if !e.killed("undo") {
			t.Fatal("undo was not killed")
		}
		e.fault = ""
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(e.path("a"), old, old); err != nil {
			t.Fatal(err)
		}
		e.ok("undo")
		e.ok("redo")
		same(t, "after redo", want, tree(t, e.dir, false))
	}
}

// TestCommandNotFound: the hint has to help with aliases and pipes.
func TestCommandNotFound(t *testing.T) {
	e := setup(t)
	out, code := e.try("run", "echo hi > x")
	if code != 127 || !strings.Contains(out, "command not found") || !strings.Contains(out, "sh -c") {
		t.Fatal(code, out)
	}
}

// TestFinderIsNoConflict: macOS keeps rewriting .DS_Store while somebody
// browses the folder.
func TestFinderIsNoConflict(t *testing.T) {
	e := setup(t)
	e.write("a", "1\n")
	e.sh("echo 2 >> a; echo view1 > .DS_Store")
	e.write(".DS_Store", "view2")
	e.ok("undo")
	if e.read("a") != "1\n" {
		t.Fatal("not undone")
	}
	e.ok("redo")
	if e.read(".DS_Store") != "view2" {
		t.Fatal("redo must bring back the latest one")
	}
}

func TestSymlinkOutOfTheProject(t *testing.T) {
	e := setup(t)
	fill(e)
	outside := filepath.Join(e.base, "outside")
	os.MkdirAll(filepath.Join(outside, "deep"), 0o755)
	os.WriteFile(filepath.Join(outside, "main.go"), []byte("precious"), 0o644)
	os.Symlink(outside, e.path("out"))
	want := tree(t, outside, true)
	before := tree(t, e.dir, true)

	// The link is not followed, and a folder that became a link neither.
	e.sh(`rm out; mv src gone; ln -s ../outside src`)
	e.ok("undo")
	same(t, "project", before, tree(t, e.dir, true))
	same(t, "outside", want, tree(t, outside, true))

	// Now the link is planted after the run. Even --force must not follow it.
	e.sh(`echo changed > src/main.go; rm -r src/deep`)
	os.RemoveAll(e.path("src"))
	os.Symlink(outside, e.path("src"))
	out, code := e.try("undo")
	if code != 1 || !strings.Contains(out, "CONFLICT") {
		t.Fatalf("no conflict (%d):\n%s", code, out)
	}
	same(t, "outside", want, tree(t, outside, true))
	e.ok("undo", "--force")
	same(t, "outside", want, tree(t, outside, true))
	if e.read("src/main.go") != "package main\n" {
		t.Fatal("not restored")
	}
}

func TestConflict(t *testing.T) {
	e := setup(t)
	e.write("a", "1")
	e.write("b", "1")
	e.write("c", "1")
	e.sh(`echo 2 > a; echo 2 > b; echo 2 > new; rm c`)
	e.write("a", "my own edit")
	e.write("new", "my own edit")
	mine := tree(t, e.dir, true)

	for _, args := range [][]string{{"undo"}, {"undo", "--dry-run"}, {"undo", "--dry-run", "--force"}} {
		out, code := e.try(args...)
		if !strings.Contains(out, "CONFLICT a (edited after the run)") || !strings.Contains(out, "CONFLICT new") {
			t.Fatalf("%v: %d\n%s", args, code, out)
		}
		if (len(args) == 1) != (code == 1) {
			t.Fatalf("%v ended with %d", args, code)
		}
		same(t, "conflict must change nothing", mine, tree(t, e.dir, true))
	}
	e.ok("undo", "--file", "b", "--file=c")
	if e.read("b") != "1" || e.read("c") != "1" || e.read("a") != "my own edit" {
		t.Fatal("--file restored the wrong files")
	}
	e.ok("redo")
	same(t, "redo of a partial undo", tree(t, e.dir, false), func() map[string]string {
		m := map[string]string{}
		for k, v := range mine {
			m[k] = v
		}
		m["."] = tree(t, e.dir, false)["."]
		return m
	}())
	e.ok("undo", "--force")
	if e.read("a") != "1" {
		t.Fatal("--force did not restore a")
	}
	if _, err := os.Stat(e.path("new")); err == nil {
		t.Fatal("--force did not remove new")
	}
	e.ok("redo")
	if e.read("a") != "my own edit" || e.read("new") != "my own edit" {
		t.Fatal("redo lost my edits")
	}
	e.write("zz", "later")
	e.ok("undo", "--force")
	if e.read("zz") != "later" {
		t.Fatal("undo touched a file the run never changed")
	}
	if _, code := e.try("undo", "--file", "../outside"); code != 1 {
		t.Fatal("--file accepted a path outside")
	}
}

func TestFileInDeletedFolder(t *testing.T) {
	e := setup(t)
	e.write("src/deep/a", "1")
	e.write("src/b", "1")
	os.Chmod(e.path("src"), 0o750)
	e.sh(`rm -r src`)
	e.ok("undo", "--file", "src/deep/a")
	if e.read("src/deep/a") != "1" {
		t.Fatal("not restored")
	}
	if _, err := os.Stat(e.path("src/b")); err == nil {
		t.Fatal("src/b was not asked for")
	}
	if i, _ := os.Stat(e.path("src")); i.Mode().Perm() != 0o750 {
		t.Fatalf("src has mode %v", i.Mode())
	}
	e.ok("redo")
	if _, err := os.Stat(e.path("src")); err == nil {
		t.Fatal("redo left src")
	}
	// A file that took the place of the folder was not asked for either.
	e.ok("undo")
	e.sh(`rm -r src; echo file > src`)
	if out, code := e.try("undo", "--file", "src/b"); code != 1 || !strings.Contains(out, "CONFLICT src ") {
		t.Fatalf("%d\n%s", code, out)
	}
	if e.read("src") != "file\n" {
		t.Fatal("src was overwritten")
	}
}

// Undo only resets the time of a file whose content is right. Editing it later
// is a conflict for redo like any other edit.
func TestEditAfterTimeReset(t *testing.T) {
	e := setup(t)
	e.write("a", "1")
	e.sh(`touch -t 200001020304 a`)
	e.ok("undo")
	e.write("a", "my own edit")
	if out, code := e.try("redo"); code != 1 || !strings.Contains(out, "CONFLICT a (edited") {
		t.Fatalf("%d\n%s", code, out)
	}
	if e.read("a") != "my own edit" {
		t.Fatal("edit lost")
	}
}

func TestKilledUndoThenOnlyOneFile(t *testing.T) {
	e := setup(t)
	fill(e)
	before := tree(t, e.dir, true)
	e.sh(mess)
	after := tree(t, e.dir, false)
	e.fault = "apply:3"
	if !e.killed("undo") {
		t.Fatal("was not killed")
	}
	e.fault = ""
	half := tree(t, e.dir, true)
	if out, code := e.try("undo", "--file", "a.txt"); code != 1 || !strings.Contains(out, "was interrupted") {
		t.Fatalf("%d\n%s", code, out)
	}
	same(t, "refused", half, tree(t, e.dir, true))
	e.ok("undo")
	same(t, "undo", before, tree(t, e.dir, true))
	e.ok("redo")
	same(t, "redo", after, tree(t, e.dir, false))
	// The same selection as before can be finished.
	e.fault = "staged:1"
	if !e.killed("undo", "--file", "a.txt") {
		t.Fatal("was not killed")
	}
	e.fault = ""
	e.ok("undo", "--file", "a.txt")
	if e.read("a.txt") != "one\ntwo\nthree\n" {
		t.Fatal("not restored")
	}
}

func TestNewFolderWithMyFilesStays(t *testing.T) {
	e := setup(t)
	e.write("a", "1")
	e.sh(`mkdir -p d/sub node_modules/x; echo 1 > d/theirs; echo 1 > d/sub/theirs`)
	e.write("d/mine", "keep me")
	out := e.ok("undo")
	if !strings.Contains(out, "keep     d ") || e.read("d/mine") != "keep me" {
		t.Fatal(out)
	}
	if _, err := os.Stat(e.path("d/sub")); err == nil {
		t.Fatal("d/sub should be gone")
	}
}

func TestSeveralRunsBackwards(t *testing.T) {
	e := setup(t)
	e.write("a", "0")
	var states []map[string]string
	for i := 1; i <= 3; i++ {
		states = append(states, tree(t, e.dir, true))
		e.sh(fmt.Sprintf(`echo %d > a; echo %d > f%d`, i, i, i))
	}
	last := tree(t, e.dir, false)
	for i := 2; i >= 0; i-- {
		e.ok("undo")
		same(t, "undo", states[i], tree(t, e.dir, true))
	}
	if out, code := e.try("undo"); code != 1 || !strings.Contains(out, "already undone") {
		t.Fatal(out)
	}
	for range 3 {
		e.ok("redo")
	}
	same(t, "redo", last, tree(t, e.dir, false))
}

// A locked folder is opened for a moment to look inside. Nothing that ends
// undocmd early may leave it open.
func TestLockedFolderStaysLocked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	e := setup(t)
	e.write("src/a", "1")
	e.sh(`echo 2 > src/a; seq 200000 > src/big; chmod 000 src`)
	locked := func(what string) {
		t.Helper()
		if i, err := os.Stat(e.path("src")); err != nil || i.Mode().Perm() != 0 {
			t.Fatalf("%s left src with mode %v", what, i.Mode())
		}
	}
	c := e.cmd("undo")
	c.Stdin = nil
	in, _ := c.StdinPipe()
	defer in.Close()
	out, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	seen := ""
	for buf := make([]byte, 4096); !strings.Contains(seen, "Continue?"); {
		n, err := out.Read(buf)
		if seen += string(buf[:n]); err != nil {
			t.Fatalf("%v\n%s", err, seen)
		}
	}
	c.Process.Signal(syscall.SIGINT)
	c.Wait()
	locked("Ctrl+C at the question")

	c = e.cmd()
	c.Path, c.Args = "/bin/sh", []string{"sh", "-c", `"$0" diff | head -1`, binary}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	locked("diff | head")
	e.ok("undo")
	if e.read("src/a") != "1" {
		t.Fatal("not restored")
	}
}

func TestKilledInAReadOnlyFolder(t *testing.T) {
	e := setup(t)
	e.write("d/a", "1")
	e.write("d/b", "1")
	e.sh(`echo 2 > d/a; echo 2 > d/b`)
	os.Chmod(e.path("d"), 0o500)
	mine := tree(t, e.dir, false)
	for i, args := range []string{"undo", "redo", "undo", "redo"} {
		e.fault = "apply:1"
		if !e.killed(args) {
			t.Fatal("was not killed")
		}
		e.fault = ""
		if i < 2 {
			e.ok(args)
			if m, _ := os.Stat(e.path("d")); m.Mode().Perm() != 0o500 {
				t.Fatalf("%s left d with mode %v", args, m.Mode())
			}
			continue
		}
		e.ok(map[string]string{"undo": "redo", "redo": "undo"}[args]) // change of mind
		if args == "undo" {
			same(t, "redo of half an undo", mine, tree(t, e.dir, false))
			e.ok("undo")
		}
	}
	e.ok("redo")
	same(t, "in the end", mine, tree(t, e.dir, false))
}

func TestKilledWhileRecreatingAFolder(t *testing.T) {
	for step := 1; step <= 4; step++ {
		e := setup(t)
		e.write("d/sub/a", "1")
		os.Chmod(e.path("d"), 0o750)
		before := tree(t, e.dir, false)
		e.sh(`rm -r d/sub`)
		os.RemoveAll(e.path("d")) // not by the run, so undo has to create it too
		e.fault = fmt.Sprintf("apply:%d", step)
		killed := e.killed("undo", "--force")
		if killed != (step <= 3) {
			t.Fatalf("step %d: killed %v", step, killed)
		}
		e.fault = ""
		if killed {
			e.ok("undo")
		}
		same(t, "undo", before, tree(t, e.dir, false))
		e.ok("redo")
		if _, err := os.Stat(e.path("d")); err == nil {
			t.Fatal("redo left d")
		}
	}
}

func TestCancel(t *testing.T) {
	e := setup(t)
	e.write("a", "1")
	e.sh(`echo 2 > a`)
	for _, in := range []string{"", "n\n", "\n"} {
		e.stdin = in
		if out, code := e.try("undo"); code != 1 || !strings.Contains(out, "Cancelled") {
			t.Fatalf("%q: %d\n%s", in, code, out)
		}
	}
	if e.read("a") != "2\n" {
		t.Fatal("changed without consent")
	}
}

func TestExitCodesAndSignals(t *testing.T) {
	e := setup(t)
	for script, want := range map[string]int{"exit 0": 0, "exit 7": 7, "kill -9 $$": 137, "kill -TERM $$": 143} {
		if out, code := e.try("run", "sh", "-c", script); code != want {
			t.Errorf("%s: got %d, want %d\n%s", script, code, want, out)
		}
	}
	if _, code := e.try("run", "surely-not-a-command"); code != 127 {
		t.Errorf("missing command: %d", code)
	}
	if out, _ := e.try("run", "sh", "-c", "cat; echo err >&2"); !strings.Contains(out, "y\n") || !strings.Contains(out, "err\n") {
		t.Errorf("input or output is lost: %s", out)
	}
	e.write("a", "1")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1} {
		c := e.cmd("run", "sh", "-c", `trap 'echo caught >> a; exit 42' INT TERM HUP USR1; echo x > up; while :; do sleep 0.05; done`)
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // no terminal
		os.Remove(e.path("up"))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, e.path("up"))
		c.Process.Signal(sig)
		c.Wait()
		if c.ProcessState.ExitCode() != 42 {
			t.Errorf("%v: exit code %d", sig, c.ProcessState.ExitCode())
		}
		if !strings.Contains(e.read("a"), "caught") {
			t.Errorf("%v did not arrive", sig)
		}
		e.ok("undo")
		if e.read("a") != "1" {
			t.Errorf("undo after %v failed", sig)
		}
	}
}

func waitFor(t *testing.T, p string) {
	t.Helper()
	for range 400 {
		if _, err := os.Stat(p); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", p)
}

func (e *env) killed(args ...string) bool {
	e.t.Helper()
	c := e.cmd(args...)
	out, _ := c.CombinedOutput()
	ws := c.ProcessState.Sys().(syscall.WaitStatus)
	if ws.Signaled() && ws.Signal() == syscall.SIGKILL {
		return true
	}
	if !c.ProcessState.Success() {
		e.t.Fatalf("%v with fault %q failed:\n%s", args, e.fault, out)
	}
	return false
}

const mess = `echo 2 > a.txt; rm -r src; mkdir -p n/m; echo n > n/m/f; mv link l2; rm bin.dat; mkdir bin.dat; echo x > bin.dat/x; chmod 700 empty`

func TestKilledDuringSnapshot(t *testing.T) {
	e := setup(t)
	fill(e)
	before := tree(t, e.dir, true)
	for _, f := range []string{"snapshot:1", "snapshot:4"} {
		e.fault = f
		if !e.killed("run", "sh", "-c", "rm -rf ./*") {
			t.Fatal("was not killed")
		}
		same(t, "the command must not run", before, tree(t, e.dir, true))
	}
	e.fault = ""
	if out := e.ok("list"); !strings.Contains(out, "No runs yet") {
		t.Fatal(out)
	}
	roundTrip(t, e, mess)
	left, _ := filepath.Glob(filepath.Join(e.store, "runs", ".tmp-*"))
	orphans, _ := filepath.Glob(filepath.Join(e.store, "objects", "[12]"))
	if len(left)+len(orphans) > 0 {
		t.Fatalf("left behind: %v %v", left, orphans)
	}
}

// many creates a few hundred files in many folders.
func many(e *env) {
	for d := range 20 {
		for f := range 20 {
			e.write(fmt.Sprintf("many/%d/%d", d, f), fmt.Sprintf("content %d of %d", f, d))
		}
	}
}

func TestManyFiles(t *testing.T) {
	e := setup(t)
	fill(e)
	many(e)
	before := tree(t, e.dir, true)
	e.fault = "snapshot:200"
	if !e.killed("run", "sh", "-c", "rm -rf ./*") {
		t.Fatal("was not killed")
	}
	e.fault = ""
	same(t, "the command must not run", before, tree(t, e.dir, true))
	roundTrip(t, e, `rm -r many/1 many/7; for i in many/*/3; do echo x >> $i; done; mv many/5 moved`)
	for _, f := range []string{"objects/1", "runs/1"} {
		if _, err := os.Stat(filepath.Join(e.store, f)); err == nil {
			t.Errorf("%s was left behind", f)
		}
	}
}

func TestUnreadableAmongMany(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	e := setup(t)
	many(e)
	os.Chmod(e.path("many/11/11"), 0)
	out, code := e.try("run", "sh", "-c", "rm -rf ./*")
	if code != 125 || !strings.Contains(out, "many/11/11") || !strings.Contains(out, "NOT run") {
		t.Fatalf("%d\n%s", code, out)
	}
	if e.read("many/19/19") != "content 19 of 19" {
		t.Fatal("the command ran")
	}
	for _, d := range []string{"objects", "runs"} {
		if left, err := os.ReadDir(filepath.Join(e.store, d)); err != nil || len(left) > 0 {
			t.Errorf("left in %s: %v %v", d, left, err)
		}
	}
}

// Progress is for terminals only; TestTerminal checks that it is shown there.
func TestNoProgressInAFile(t *testing.T) {
	e := setup(t)
	for i := range 10 {
		e.write(strconv.Itoa(i), "x")
	}
	c := e.cmd("run", "true")
	c.Env = append(c.Env, "UNDOCMD_SLOW=snapshot:150ms")
	out, err := c.CombinedOutput()
	if err != nil || strings.Contains(string(out), "\r") || strings.Contains(string(out), "saved") {
		t.Fatalf("%v\n%q", err, out)
	}
}

func TestKilledAfterTheCommand(t *testing.T) {
	e := setup(t)
	fill(e)
	before := tree(t, e.dir, true)
	e.fault = "finished:1"
	if !e.killed("run", "sh", "-ec", mess) {
		t.Fatal("was not killed")
	}
	after := tree(t, e.dir, false)
	e.fault = ""
	if out := e.ok("list"); !strings.Contains(out, "interrupted") {
		t.Fatal(out)
	}
	e.ok("diff")
	if out := e.ok("undo"); !strings.Contains(out, "was killed during this run") {
		t.Fatal(out)
	}
	same(t, "undo", before, tree(t, e.dir, true))
	e.ok("redo")
	same(t, "redo", after, tree(t, e.dir, false))
	e.ok("undo")
	same(t, "undo again", before, tree(t, e.dir, true))
}

func TestKilledWhileTheCommandRuns(t *testing.T) {
	e := setup(t)
	fill(e)
	before := tree(t, e.dir, true)
	pidfile := filepath.Join(e.base, "pid")
	c := e.cmd("run", "sh", "-c", `echo $$ > "$0"; rm -rf ./*; echo x > up; while :; do sleep 0.05; done`, pidfile)
	c.Stdin = nil
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e.path("up"))
	c.Process.Kill()
	c.Wait()
	b, _ := os.ReadFile(pidfile)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if out, code := e.try("undo"); code != 1 || !strings.Contains(out, "still running") {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("undo during a running command: %d\n%s", code, out)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	for range 200 {
		if syscall.Kill(pid, 0) != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	e.ok("undo")
	same(t, "undo", before, tree(t, e.dir, true))
}

func TestKilledBeforeTheCommandStarts(t *testing.T) {
	e := setup(t)
	e.write("a", "1")
	e.fault = "ready:1"
	if !e.killed("run", "sh", "-c", "echo 2 > a") {
		t.Fatal("was not killed")
	}
	e.fault = ""
	e.write("a", "3")
	if out := e.ok("undo"); !strings.Contains(out, "right when the command started") {
		t.Fatal(out)
	}
	if e.read("a") != "1" {
		t.Fatal("not restored")
	}
}

// TestKilledDuringUndoAndRedo kills undo and redo after every single step.
func TestKilledDuringUndoAndRedo(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		for step, done := 0, false; !done; step++ {
			point := "staged:1"
			if step > 0 {
				point = fmt.Sprintf("apply:%d", step)
			}
			t.Run(fmt.Sprintf("%v/%s", interrupted, point), func(t *testing.T) {
				e := setup(t)
				fill(e)
				before := tree(t, e.dir, true)
				if interrupted {
					e.fault = "finished:1"
					e.killed("run", "sh", "-ec", mess)
				} else {
					e.sh(mess)
				}
				after := tree(t, e.dir, false)
				e.fault = point
				done = !e.killed("undo")
				e.fault = ""
				if !done {
					e.ok("undo")
				}
				same(t, "undo", before, tree(t, e.dir, true))
				e.fault = point
				if e.killed("redo") {
					e.fault = ""
					if step%2 == 0 {
						e.ok("redo")
					} else {
						// Changing one's mind halfway has to work as well.
						e.ok("undo")
						same(t, "undo of half a redo", before, tree(t, e.dir, true))
						e.ok("redo")
					}
				}
				e.fault = ""
				same(t, "redo", after, tree(t, e.dir, false))
				e.ok("undo")
				same(t, "undo at the end", before, tree(t, e.dir, true))
			})
			if t.Failed() {
				return
			}
			if step > 100 {
				t.Fatal("endless")
			}
		}
	}
}

func TestStorageIsPrivate(t *testing.T) {
	e := setup(t)
	fill(e)
	e.sh(`echo changed >> .env; echo x > .git-credentials`)
	e.ok("undo")
	n := 0
	err := filepath.WalkDir(e.store, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		i, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if i.Mode().Perm() != want {
			t.Errorf("%s has mode %v", p, i.Mode())
		}
		if !d.IsDir() {
			if i.Sys().(*syscall.Stat_t).Nlink != 1 {
				t.Errorf("%s is a hard link", p)
			}
			b, _ := os.ReadFile(p)
			if bytes.Contains(b, []byte("hunter2")) && !strings.Contains(p, "/objects/") {
				t.Errorf("%s holds a secret", p)
			}
			n++
		}
		return nil
	})
	if err != nil || n == 0 {
		t.Fatal(err, n)
	}
	for _, args := range [][]string{{"undo", "--dry-run"}, {"list"}, {"diff", "--stat"}, {"redo"}} {
		if out, _ := e.try(args...); strings.Contains(out, "hunter2") || strings.Contains(out, "SECRET") {
			t.Errorf("%v prints a secret:\n%s", args, out)
		}
	}
}

func TestIgnored(t *testing.T) {
	e := setup(t)
	e.write("node_modules/x/i.js", "x")
	e.write("big.iso", "x")
	e.write(".cache/y", "y")
	e.write("a", "1")
	e.write(".undocmdignore", "# large files\n*.iso\n!.cache/\n")
	out := e.sh(`rm -r node_modules .cache big.iso a`)
	for _, want := range []string{"NOT protected: node_modules", "NOT protected: big.iso"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "NOT protected: .cache") {
		t.Error(out)
	}
	e.ok("undo")
	if e.read(".cache/y") != "y" || e.read("a") != "1" {
		t.Error("not restored")
	}
	if _, err := os.Stat(e.path("node_modules")); err == nil {
		t.Error("node_modules cannot have come back")
	}
}

func TestWatch(t *testing.T) {
	e := setup(t)
	other := filepath.Join(e.base, "other place")
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(other, "f"), []byte("1"), 0o644)
	e.write("a", "1")
	e.write("node_modules/m", "1")
	os.MkdirAll(e.path("sub"), 0o755)
	want, wantOther := tree(t, e.dir, true), tree(t, other, true)
	e.ok("run", "--watch", other, "--watch=node_modules", "--watch", "sub", "sh", "-c",
		`rm a node_modules/m "$0/f"; echo x > "$0/g"; echo x > sub/s`, other)
	e.ok("undo")
	same(t, "project", want, tree(t, e.dir, true))
	same(t, "other", wantOther, tree(t, other, true))
}

func TestRefusals(t *testing.T) {
	e := setup(t)
	e.write("a", "1")
	refuse := func(what, text string, args ...string) {
		t.Helper()
		out, code := e.try(append(append([]string{"run"}, args...), "sh", "-c", "echo ran > a")...)
		if code != 125 || !strings.Contains(out, text) || !strings.Contains(out, "NOT run") || e.read("a") != "1" {
			t.Errorf("%s: code %d\n%s", what, code, out)
		}
	}
	refuse("missing folder", "no such file", "--watch", "missing")
	refuse("parent of the storage", "stored inside", "--watch", filepath.Dir(e.store))

	good := e.store
	e.store = e.path("inside")
	refuse("storage in the project", "stored inside")
	if _, err := os.Stat(e.store); err == nil {
		t.Error("created the storage inside the project")
	}
	e.store = good
	if os.Geteuid() != 0 {
		e.write("locked", "x")
		os.Chmod(e.path("locked"), 0)
		refuse("unreadable file", "locked")
	}
	if _, code := e.try("undo", "nonsense"); code != 2 {
		t.Error("nonsense accepted")
	}
}

func TestHistoryLimit(t *testing.T) {
	e := setup(t)
	os.MkdirAll(e.store, 0o700)
	os.WriteFile(filepath.Join(e.store, "config.json"), []byte(`{"keep": 3}`), 0o600)
	e.write("steady", strings.Repeat("s", 5000))
	old := time.Now().Add(-time.Hour)
	os.Chtimes(e.path("steady"), old, old)
	time.Sleep(2100 * time.Millisecond) // old enough to be used again
	for i := range 6 {
		e.sh(fmt.Sprintf("echo %d > f", i))
	}
	out := e.ok("list")
	if n := strings.Count(out, "exit 0"); n != 3 || !strings.Contains(out, "\n6 ") || strings.Contains(out, "\n3 ") {
		t.Fatalf("%d runs:\n%s", n, out)
	}
	copies := 0
	filepath.WalkDir(filepath.Join(e.store, "objects"), func(p string, d fs.DirEntry, err error) error {
		if i, _ := d.Info(); i != nil && i.Size() == 5000 && !d.IsDir() {
			copies++
		}
		return err
	})
	if copies != 1 {
		t.Errorf("an unchanged file was saved %d times", copies)
	}
	e.ok("undo")
	e.ok("gc", "--keep", "0")
	if !strings.Contains(e.ok("list"), "No runs yet") {
		t.Error("gc --keep 0 left something")
	}
	if e.read("f") != "4\n" {
		t.Error("undo")
	}
	e.ok("redo")
	if e.read("f") != "5\n" {
		t.Error("redo must survive gc")
	}
	e.ok("gc", "--keep", "0")
	if left, _ := os.ReadDir(filepath.Join(e.store, "objects")); len(left) != 0 {
		t.Errorf("objects left: %v", left)
	}
	os.Remove(e.path("steady"))
	e.sh("echo again > f")
	e.ok("undo")
}

func TestDiff(t *testing.T) {
	e := setup(t)
	fill(e)
	e.sh(`printf 'one\n2\nthree\n' > a.txt; rm src/main.go; printf 'x\ny\n' > new.txt; printf '\0z' > bin.dat; chmod 600 link .env; touch src/deep/er/x.txt`)
	out := e.ok("diff")
	for _, want := range []string{"M  a.txt  +1 -1", "    -two", "    +2", "     one", "D  src/main.go  +0 -1",
		"A  new.txt  +2 -0", "M  bin.dat  (binary, 6 B became 2 B)", "only the modification time"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if out := e.ok("diff", "1", "--stat"); strings.Contains(out, "-two") || !strings.Contains(out, "+1 -1") {
		t.Error(out)
	}
	if out := e.ok("diff", "--file", "src"); !strings.Contains(out, "src/main.go") || strings.Contains(out, "M  a.txt") {
		t.Error(out)
	}
	if out, code := e.try("diff", "--file", "nothing"); code != 1 || !strings.Contains(out, "did not change") {
		t.Error(code, out)
	}
	e.write("a.txt", "again")
	if out := e.ok("diff"); !strings.Contains(out, "edited again after the run") {
		t.Error(out)
	}
}

func TestOnlyThisFolder(t *testing.T) {
	e := setup(t)
	e.write("a", "1")
	e.sh("echo 2 > a")
	second := *e
	second.dir = filepath.Join(e.base, "second")
	os.MkdirAll(second.dir, 0o755)
	if out, code := second.try("undo"); code != 1 || !strings.Contains(out, "no run recorded") {
		t.Fatalf("undo used a run of another folder:\n%s", out)
	}
	second.sh("echo 1 > b")
	e.ok("undo")
	if e.read("a") != "1" || second.read("b") != "1\n" {
		t.Fatal("wrong run undone")
	}
}

func TestCopyOnWrite(t *testing.T) {
	if os.Getenv("UNDOCMD_EXPECT_COW") == "" {
		t.Skip("this disk is not known to support copy-on-write")
	}
	e := setup(t)
	e.write("a", strings.Repeat("data", 100000))
	if out := e.sh("printf X >> a"); strings.Contains(out, "full copy") {
		t.Fatal(out)
	}
	e.ok("undo")
	if e.read("a") != strings.Repeat("data", 100000) {
		t.Fatal("damaged")
	}
}

// TestFullDisk needs a small, empty filesystem in UNDOCMD_SMALLFS.
func TestFullDisk(t *testing.T) {
	small := os.Getenv("UNDOCMD_SMALLFS")
	if small == "" {
		t.Skip("UNDOCMD_SMALLFS is not set")
	}
	fillDisk := func(name string, leave int) {
		f, err := os.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		buf := make([]byte, 64<<10)
		rand.Read(buf)
		var size int64
		for {
			n, err := f.Write(buf)
			size += int64(n)
			if err != nil {
				break
			}
		}
		f.Truncate(max(0, size-int64(leave)))
		f.Sync()
	}
	random := func(n int) string {
		b := make([]byte, n)
		rand.Read(b)
		return string(b)
	}
	dir := func(t *testing.T) string {
		d, err := os.MkdirTemp(small, "t-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	t.Run("snapshot", func(t *testing.T) {
		e := setupIn(t, t.TempDir(), dir(t))
		e.write("big", random(200<<20))
		before := tree(t, e.dir, true)
		out, code := e.try("run", "sh", "-c", "rm -rf ./*")
		if code != 125 || !strings.Contains(out, "not enough free space") || !strings.Contains(out, "NOT run") {
			t.Fatalf("%d\n%s", code, out)
		}
		same(t, "project", before, tree(t, e.dir, true))
	})
	t.Run("undo cannot stage", func(t *testing.T) {
		e := setupIn(t, dir(t), t.TempDir())
		e.write("big", random(12<<20))
		e.write("small", "1")
		before := tree(t, e.dir, false)
		e.sh("rm big; echo 2 > small")
		filler := filepath.Join(e.base, "filler")
		fillDisk(filler, 4<<20)
		after := tree(t, e.dir, true)
		out, code := e.try("undo")
		if code != 1 {
			t.Fatalf("%d\n%s", code, out)
		}
		now := tree(t, e.dir, true)
		delete(now, ".")
		delete(after, ".") // its time changes with the staging folder
		same(t, "a failed undo must change nothing", after, now)
		os.Remove(filler)
		e.ok("undo")
		same(t, "undo with space", before, tree(t, e.dir, false))
	})
	t.Run("undo cannot save", func(t *testing.T) {
		e := setupIn(t, t.TempDir(), dir(t))
		e.write("a", "1")
		e.write("b", "1")
		e.ok("run", "sh", "-c", `head -c 20000000 /dev/urandom > a; echo 2 > b`)
		filler := filepath.Join(filepath.Dir(e.store), "filler")
		fillDisk(filler, 6<<20)
		after := tree(t, e.dir, true)
		out, code := e.try("undo")
		if code != 1 || !strings.Contains(out, "nothing was changed") {
			t.Fatalf("%d\n%s", code, out)
		}
		same(t, "a failed undo must change nothing", after, tree(t, e.dir, true))
		os.Remove(filler)
		e.ok("undo")
		if e.read("a") != "1" {
			t.Fatal("undo with space")
		}
	})
}

// TestTerminal drives undocmd through a real pseudo-terminal.
func TestTerminal(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("python3 is needed in CI")
		}
		t.Skip("python3 not found")
	}
	script, _ := filepath.Abs("terminal.py")
	e := setup(t)
	e.write("a", "1")
	c := e.cmd()
	c.Path, c.Args = py, []string{py, script, binary}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
}

// messes returns a generator of random shell scripts.
func messes(r *rand.Rand) func(n int) string {
	names := []string{"a", "b", "B", "ž", "d e", ".x"}
	p := func() string {
		parts := make([]string, 1+r.Intn(3))
		for i := range parts {
			parts[i] = names[r.Intn(len(names))]
		}
		return "'./" + strings.Join(parts, "/") + "'"
	}
	return func(n int) string {
		var b strings.Builder
		for range n {
			switch r.Intn(9) {
			case 0, 1:
				fmt.Fprintf(&b, "echo %d > %s\n", r.Intn(100), p())
			case 2:
				fmt.Fprintf(&b, "mkdir -p %s\n", p())
			case 3:
				fmt.Fprintf(&b, "rm -rf %s\n", p())
			case 4:
				fmt.Fprintf(&b, "mv %s %s\n", p(), p())
			case 5:
				fmt.Fprintf(&b, "ln -s %s %s\n", p(), p())
			case 6:
				fmt.Fprintf(&b, "[ -L %[2]s ] || chmod %[1]s %[2]s\n", []string{"700", "755", "500", "644"}[r.Intn(3)], p())
			case 7:
				fmt.Fprintf(&b, "[ -e %[1]s ] && touch %[1]s\n", p())
			case 8:
				fmt.Fprintf(&b, "mkdir -p %[1]s && echo %[2]d > %[1]s/f\n", p(), r.Intn(9))
			}
		}
		return "exec 2>/dev/null\n" + b.String() + "true\n"
	}
}

func rounds() int {
	if n, err := strconv.Atoi(os.Getenv("UNDOCMD_ROUNDS")); err == nil {
		return n
	}
	return 60
}

// TestRandomKills adds edits of the user and kills undo and redo at a random
// step. Whatever happens, finishing the undo and then the redo has to lead back
// to exactly what was there before the undo.
func TestRandomKills(t *testing.T) {
	for seed := range rounds() {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(int64(seed) + 1e6))
			e := setup(t)
			gen := messes(r)
			sh := func(script string) {
				c := e.cmd()
				c.Path, c.Args = "/bin/sh", []string{"sh", "-c", script}
				if out, err := c.CombinedOutput(); err != nil {
					t.Fatalf("%v %s", err, out)
				}
			}
			sh(gen(25))
			before := tree(t, e.dir, false)
			script, edits := gen(1+r.Intn(20)), ""
			e.ok("run", "sh", "-c", script)
			if r.Intn(3) > 0 {
				edits = gen(1 + r.Intn(4))
				sh(edits)
			}
			mine := tree(t, e.dir, false)
			what := "\n--- run\n" + script + "--- edits\n" + edits
			point := func() string {
				if n := r.Intn(12); n > 0 {
					return fmt.Sprintf("apply:%d", n)
				}
				return "staged:1"
			}
			step := func(args ...string) (string, int) {
				for range r.Intn(3) {
					e.fault = point()
					out, code := e.try(args...)
					e.fault = ""
					if code != -1 {
						return out, code
					}
				}
				return e.try(args...)
			}
			out, code := step("undo", "--force")
			if code != 0 {
				if !strings.Contains(out, "BLOCKED") {
					t.Fatalf("undo: %d\n%s%s", code, out, what)
				}
				same(t, "a refused undo must change nothing"+what, mine, tree(t, e.dir, false))
				return
			}
			if edits == "" {
				same(t, "undo"+what, before, tree(t, e.dir, false))
			}
			if out, code := step("redo"); code != 0 && !strings.Contains(out, "no undo to reverse") {
				t.Fatalf("redo: %d\n%s%s", code, out, what)
			}
			same(t, "redo"+what, mine, tree(t, e.dir, false))
		})
	}
}

// TestRandom makes random messes and checks that undo and redo are exact.
func TestRandom(t *testing.T) {
	for seed := range rounds() {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(int64(seed)))
			e := setup(t)
			gen := messes(r)
			prep := e.cmd()
			prep.Path, prep.Args = "/bin/sh", []string{"sh", "-c", gen(25)}
			if out, err := prep.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			before := tree(t, e.dir, false)
			script := gen(1 + r.Intn(20))
			e.ok("run", "sh", "-c", script)
			after := tree(t, e.dir, false)
			if !regexp.MustCompile(`(?m)^Done|^Nothing`).MatchString(e.ok("undo")) {
				t.Fatal("undo")
			}
			// Creating and removing a file leaves only a new folder timestamp,
			// which does not count as a change.
			same(t, "undo of\n"+script, before, tree(t, e.dir, false))
			if out, code := e.try("redo"); code != 0 && !strings.Contains(out, "no undo to reverse") {
				t.Fatal(out)
			}
			same(t, "redo of\n"+script, after, tree(t, e.dir, false))
		})
	}
}
