//go:build linux || darwin

package test

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clean checks that no copy is left behind.
func (e *env) clean() {
	e.t.Helper()
	if left, _ := filepath.Glob(filepath.Join(e.store, "trials", "*")); len(left) > 0 {
		e.t.Errorf("copies were left behind: %v", left)
	}
}

func lines(n int, change map[int]string) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		if s, ok := change[i]; ok {
			b.WriteString(s + "\n")
		} else {
			fmt.Fprintf(&b, "line %d\n", i)
		}
	}
	return b.String()
}

func want(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("the output lacks %q:\n%s", p, out)
		}
	}
}

// One line out of many changes is to blame. Everything else has to stay: the
// rest of that run, later runs, and what was edited by hand.
func TestFixTakesBackOnlyWhatBrokeIt(t *testing.T) {
	c := newClaude(t)
	c.write("a.txt", lines(60, nil))
	c.write("b.txt", lines(60, nil))
	c.write(".env", "KEY=1\n")
	c.turn("first", func() { c.write("first.txt", "1\n") })
	c.turn("improve everything", func() {
		c.write("a.txt", lines(60, map[int]string{5: "good 5", 20: "BUG", 40: "good 40"}))
		c.write("b.txt", lines(60, map[int]string{10: "good 10"}))
		c.write("new.txt", "new\n")
	})
	c.turn("later work", func() {
		c.write("a.txt", lines(60, map[int]string{5: "good 5", 20: "BUG", 30: "later 30", 40: "good 40"}))
		c.write("later.txt", "later\n")
	})
	mine := map[int]string{5: "good 5", 20: "BUG", 30: "later 30", 40: "good 40", 55: "mine 55"}
	c.write("a.txt", lines(60, mine))
	before := tree(t, c.dir, false)

	out := c.ok("fix", "--dry-run", "sh", "-c", "! grep -q BUG a.txt && test -f .env")
	want(t, out, "claude: improve everything", "Only 1 of the 5 changes has to go", "Dry run")
	same(t, "a dry run", before, tree(t, c.dir, false))

	out = c.ok("fix", "! grep -q BUG a.txt && test -f .env")
	delete(mine, 20)
	if got := c.read("a.txt"); got != lines(60, mine) {
		t.Errorf("a.txt is wrong:\n%s\n%s", got, out)
	}
	for p, s := range map[string]string{"b.txt": lines(60, map[int]string{10: "good 10"}), "new.txt": "new\n",
		"later.txt": "later\n", "first.txt": "1\n", ".env": "KEY=1\n"} {
		if c.read(p) != s {
			t.Errorf("%s was changed", p)
		}
	}
	c.clean()
	news := c.must("UserPromptSubmit", map[string]any{"prompt": "go on"})
	want(t, news, "undocmd fix", "improve everything", "a.txt", "grep -q BUG")
	want(t, c.ok("fix", "! grep -q BUG a.txt"), "nothing to fix")
	want(t, c.ok("redo", "--yes"), "reverse the fix of run 2")
	same(t, "fix and redo", before, tree(t, c.dir, false))
}

func TestFixFiles(t *testing.T) {
	e := setup(t)
	e.write("keep/old.txt", "old\n")
	e.write("run.sh", "#!/bin/sh\necho hi\n")
	os.Chmod(e.path("run.sh"), 0o755)
	for name, x := range map[string]struct{ do, test string }{
		"added":    {"mkdir -p x/y; echo 1 > x/y/bad; echo 2 > x/good", "! test -e x/y/bad"},
		"script":   {"rm run.sh; echo 7 > other", "./run.sh"},
		"deleted":  {"rm -r keep; echo 3 > other", "test -f keep/old.txt"},
		"mode":     {"chmod -x run.sh; echo 4 > other", "./run.sh"},
		"binary":   {"printf 'a\\000b' > keep/old.txt; echo 5 > other", "grep -q old keep/old.txt"},
		"link":     {"ln -s nowhere l; echo 6 > other", "! test -L l"},
		"replaced": {"rm keep/old.txt; ln -s ../run.sh keep/old.txt", "grep -q old keep/old.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			start := tree(t, e.dir, false)
			e.sh(x.do)
			e.write("after.txt", name)
			broken := tree(t, e.dir, false)
			out := e.ok("fix", x.test)
			c := exec.Command("sh", "-c", x.test)
			c.Dir = e.dir
			if err := c.Run(); err != nil {
				t.Errorf("still broken: %v\n%s", err, out)
			}
			if e.read("after.txt") != name {
				t.Error("later work is gone")
			}
			if name == "added" {
				if _, err := os.Stat(e.path("x/y")); err == nil {
					t.Error("an empty folder was left behind")
				}
				e.read("x/good")
			}
			e.ok("redo", "--yes")
			same(t, "redo", broken, tree(t, e.dir, false))
			os.Remove(e.path("after.txt"))
			e.ok("undo", "--yes")
			same(t, "undo after redo", start, tree(t, e.dir, false))
		})
	}
	e.clean()
}

// Making a test pass by deleting it is not a fix.
func TestFixKeepsTests(t *testing.T) {
	e := setup(t)
	e.write("sum.txt", "4\n")
	check := "for t in tests/*; do test -e $t || continue; sh $t || exit 1; done"
	e.write("tests/one.sh", "grep -q 4 sum.txt\n")
	e.sh(`echo 5 > sum.txt; echo "grep -qE '[0-9]' sum.txt" > tests/two.sh`)
	out := e.ok("fix", check)
	want(t, out, "but with its tests")
	if e.read("sum.txt") != "4\n" || e.read("tests/two.sh") == "" {
		t.Errorf("the wrong part was taken back:\n%s", out)
	}
	// The new test needs what the run added. Then both have to go.
	e.sh(`echo x > feature.txt; echo 'test -f nothing' > tests/three.sh`)
	out = e.ok("fix", check)
	want(t, out, "Careful", "tests/three.sh")
	e.clean()
}

func TestFixHopeless(t *testing.T) {
	e := setup(t)
	e.write("a.txt", lines(9, nil))
	if out, code := e.try("fix", "false"); code != 1 || !strings.Contains(out, "no run") {
		t.Errorf("%d: %s", code, out)
	}
	e.sh("sed 's/line 5/BUG/' a.txt > b; mv b a.txt")
	e.sh("sed 's/BUG/BUG and more/' a.txt > b; mv b a.txt")
	before := tree(t, e.dir, false)
	for cmd, say := range map[string]string{
		"! grep -q BUG a.txt": "the same lines were changed again later",
		"echo oh no; false":   "oh no",
		"no-such-command-1":   "not found",
	} {
		out, code := e.try("fix", cmd)
		if code != 1 || !strings.Contains(out, say) {
			t.Errorf("%q ended with %d:\n%s", cmd, code, out)
		}
	}
	for _, args := range [][]string{{"fix"}, {"fix", "--nope", "true"}} {
		if out, code := e.try(args...); code != 2 {
			t.Errorf("%q ended with %d:\n%s", args, code, out)
		}
	}
	e.stdin = "n\n"
	e.write("c.txt", "BAD\n")
	e.ok("run", "true")
	e.sh("echo WORSE > c.txt")
	before["c.txt"] = tree(t, e.dir, false)["c.txt"]
	if out, code := e.try("fix", "! grep -q WORSE c.txt"); code != 1 || !strings.Contains(out, "Cancelled") {
		t.Errorf("%d: %s", code, out)
	}
	same(t, "a fix that did not happen", before, tree(t, e.dir, false))
	e.clean()
}

// The command may do anything to its copy, but the project stays as it is,
// and every try starts clean.
func TestFixCopies(t *testing.T) {
	e := setup(t)
	e.write("src/a.txt", "ok\n")
	e.write("packages/lib/v.txt", "1\n")
	e.write("node_modules/dep/index", "dep\n")
	e.write("node_modules/@org/other/index", "other\n")
	os.Symlink("../packages/lib", e.path("node_modules/lib"))
	os.Symlink(e.path("src"), e.path("absolute"))
	os.Mkdir(e.path("locked"), 0o755)
	e.write("locked/f", "f\n")
	os.Chmod(e.path("locked"), 0o555)
	e.sh("echo 2 > packages/lib/v.txt")
	e.sh("echo fine > c.txt")
	before := tree(t, e.dir, true)
	test := `test ! -e trash && echo trash > trash && mkdir -p deep/er && touch deep/er/x
		grep -q dep node_modules/dep/index && grep -q other node_modules/@org/other/index
		grep -q ok absolute/a.txt && echo broken > absolute/a.txt
		chmod 700 locked && rm -r locked src && grep -q 1 node_modules/lib/v.txt`
	e.write("../test.sh", "set -e\n"+test)
	out := e.ok("fix", "--dry-run", "sh", filepath.Join(e.base, "test.sh"))
	want(t, out, "packages/lib/v.txt", "Dry run")
	same(t, "the command", before, tree(t, e.dir, true))
	e.clean()
}

func TestFixInSubfolderAndGit(t *testing.T) {
	e := setup(t)
	git := func(s string) { e.t.Helper(); e.sh("git " + s) }
	e.write("sub/a.txt", lines(20, nil))
	git("init -q && git add . && git commit -qm one")
	e.sh("sed 's/line 3/BUG/' sub/a.txt > b; mv b sub/a.txt; git commit -qam two")
	e.sh("sed 's/line 15/later/' sub/a.txt > b; mv b sub/a.txt; git commit -qam three")
	c := e.cmd("fix", "--yes", "! grep -q BUG a.txt && git status")
	c.Dir = e.path("sub")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := e.read("sub/a.txt"); got != lines(20, map[int]string{15: "later"}) {
		t.Errorf("wrong:\n%s", got)
	}
	log := exec.Command("git", "log", "--format=%s")
	log.Dir = e.dir
	if out, _ := log.Output(); string(out) != "three\ntwo\none\n" {
		t.Errorf("the history of Git changed: %s", out)
	}
}

func TestFixNoticesEdits(t *testing.T) {
	e := setup(t)
	e.write("a.txt", "ok\n")
	e.sh("echo BUG > a.txt")
	out, code := e.try("fix", "echo mine > "+e.path("mine.txt")+"; ! grep -q BUG a.txt")
	if code != 1 || !strings.Contains(out, "mine.txt changed while") {
		t.Errorf("%d: %s", code, out)
	}
	if e.read("a.txt") != "BUG\n" {
		t.Error("it was changed anyway")
	}
}

func TestFixStopped(t *testing.T) {
	e := setup(t)
	e.write("a.txt", "ok\n")
	e.sh("echo BUG > a.txt")
	pid := filepath.Join(e.base, "pid")
	c := e.cmd("fix", fmt.Sprintf("sleep 60 & echo $! > %s.tmp; mv %s.tmp %s; wait", pid, pid, pid))
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, pid)
	// Others can use the storage while the command runs.
	e.ok("list")
	e.ok("gc")
	c.Process.Signal(os.Interrupt)
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		c.Process.Kill()
		t.Fatal("it did not stop")
	}
	if c.ProcessState.ExitCode() != 1 {
		t.Errorf("ended with %v", c.ProcessState)
	}
	b, _ := os.ReadFile(pid)
	if exec.Command("sh", "-c", "sleep 0.2; kill -0 "+strings.TrimSpace(string(b))).Run() == nil {
		t.Error("the command is still running")
	}
	e.clean()
}

// Many random runs, one of which breaks the test.
func TestFixRandom(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for round := 0; round < 12; round++ {
		e := setup(t)
		const files, length, runs = 4, 200, 9
		now := make([]map[int]string, files)
		save := func() {
			for i := range now {
				e.write(fmt.Sprintf("d%d/f.txt", i), lines(length, now[i]))
			}
		}
		for i := range now {
			now[i] = map[int]string{}
		}
		save()
		bad := 1 + r.Intn(runs)
		var bf, bl int
		for n := 1; n <= runs; n++ {
			for k := 0; k < 4; k++ {
				// Every run gets lines of its own, so that nothing overlaps.
				now[r.Intn(files)][(n*20+k*4)-10] = fmt.Sprintf("run %d.%d", n, k)
			}
			if n == bad {
				bf, bl = r.Intn(files), n*20-2+r.Intn(2)*9
				now[bf][bl] = "BUG"
			}
			staged := filepath.Join(e.base, "next")
			os.RemoveAll(staged)
			for i := range now {
				os.MkdirAll(filepath.Join(staged, fmt.Sprintf("d%d", i)), 0o755)
				os.WriteFile(filepath.Join(staged, fmt.Sprintf("d%d/f.txt", i)), []byte(lines(length, now[i])), 0o644)
			}
			e.ok("run", "cp", "-R", staged+"/.", ".")
		}
		out := e.ok("fix", "--yes", "! grep -rq BUG .")
		want(t, out, fmt.Sprintf("It worked before run %d and not after it", bad))
		delete(now[bf], bl)
		for i := range now {
			if got := e.read(fmt.Sprintf("d%d/f.txt", i)); got != lines(length, now[i]) {
				t.Fatalf("round %d: file %d is wrong\n%s", round, i, out)
			}
		}
		e.clean()
	}
}

// Killed at any moment, redo leads back to where it started, and the next fix
// works.
func TestFixKilled(t *testing.T) {
	for step := 1; ; step++ {
		e := setup(t)
		e.write("a.txt", lines(30, nil))
		e.write("gone/b.txt", "b\n")
		e.sh("sed 's/line 9/BUG/' a.txt > c; mv c a.txt; rm -r gone; echo BUG > d.txt")
		before := tree(t, e.dir, false)
		test := "! grep -q BUG a.txt d.txt && test -f gone/b.txt"
		e.fault = fmt.Sprintf("apply:%d", step)
		if !e.killed("fix", "--yes", test) {
			if step < 4 {
				t.Errorf("only %d steps", step)
			}
			return
		}
		e.fault = ""
		if out, code := e.try("fix", "--yes", test); code != 1 || !strings.Contains(out, "undocmd redo") {
			t.Errorf("%d: %s", code, out)
		}
		e.ok("redo", "--yes")
		same(t, "redo of a killed fix", before, tree(t, e.dir, false))
		e.ok("fix", "--yes", test)
		if e.read("a.txt") != lines(30, nil) || e.read("gone/b.txt") != "b\n" {
			t.Error("the second fix is wrong")
		}
		e.clean()
	}
}

func TestFixKilledDuringTheCommand(t *testing.T) {
	e := setup(t)
	e.write("a.txt", "ok\n")
	e.sh("echo BUG > a.txt")
	flag := filepath.Join(e.base, "flag")
	c := e.cmd("fix", "touch "+flag+"; sleep 1; false")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, flag)
	c.Process.Kill()
	c.Wait()
	e.ok("run", "true")
	e.clean()
}

// Two runs broke it. Taking back one of them does not help, and then nothing
// may change.
func TestFixTwoCauses(t *testing.T) {
	e := setup(t)
	e.write("a.txt", "ok\n")
	e.sh("echo BUG > b.txt")
	e.sh("echo BUG > c.txt")
	before := tree(t, e.dir, false)
	out, code := e.try("fix", "--yes", "! grep -rq BUG .")
	if code != 1 || !strings.Contains(out, "Something else broke it as well") {
		t.Errorf("%d: %s", code, out)
	}
	same(t, "a hopeless fix", before, tree(t, e.dir, false))
}
