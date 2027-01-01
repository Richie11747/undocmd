//go:build linux || darwin

package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/snapshot"
	"github.com/Richie11747/undocmd/internal/store"
)

// Larger files are only reported, not compared line by line.
const diffLimit = 2 << 20

func diffCmd(args []string) error {
	o, err := parse(args, true, []string{"--stat"}, []string{"--file"})
	if err != nil {
		return err
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Unlock()
	all, err := st.List()
	if err != nil {
		return err
	}
	m, err := pick(all, o.id, false)
	if err != nil {
		return err
	}
	changes, err := changesOf(st, m)
	if err != nil {
		return err
	}
	none := len(changes) == 0
	if changes, err = only(changes, m, o.values["--file"]); err != nil {
		return err
	}
	fs, done, err := folders(m)
	if err != nil {
		return err
	}
	defer done()

	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	d := &differ{st: st, fs: fs, roots: m.Roots, out: out, colour: colour(os.Stdout),
		safe: term.IsTerminal(int(os.Stdout.Fd())), stat: o.bools["--stat"]}
	state := counts(m)
	switch {
	case m.Active():
		state = "still running"
	case m.Open():
		state = "not finished; showing everything that differs now"
	case m.Status != store.StatusDone:
		state = "interrupted; showing everything that differs now"
	case m.Undone:
		state += "; undone"
	}
	fmt.Fprintf(out, "Run %d: %s (%s)\n", m.ID, command(m), state)
	if none {
		fmt.Fprintln(out, "No changes.")
	}
	for i := range changes {
		if err := d.change(&changes[i]); err != nil {
			return err
		}
	}
	return out.Flush()
}

type differ struct {
	st           *store.Store
	fs           []*snapshot.Folder
	roots        []store.Raw
	out          *bufio.Writer
	colour, stat bool
	safe         bool // replace control characters
}

func (d *differ) paint(code, s string) string {
	if !d.colour {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (d *differ) change(c *store.Change) error {
	b, a := c.Before, c.After
	letter, code := "M", "33"
	switch {
	case b == nil:
		letter, code = "A", "32"
	case a == nil:
		letter, code = "D", "31"
	}
	var notes []string
	if b != nil && a != nil {
		switch {
		case b.Kind != a.Kind:
			notes = append(notes, b.Kind+" became "+a.Kind)
		case b.Mode != a.Mode && b.Kind != fsx.Link:
			notes = append(notes, fmt.Sprintf("mode %04o became %04o", b.Mode, a.Mode))
		}
	}
	name := place(d.roots, c.Root, string(c.Path))
	for _, e := range []*store.Entry{b, a} {
		if e != nil && e.Kind == fsx.Dir && string(c.Path) != "." {
			name += "/"
			break
		}
	}
	if e := a; e != nil && e.Kind == fsx.Link {
		notes = append(notes, "link to "+show(string(e.Target)))
	}

	var old, now []byte
	lines := false
	isFile := func(e *store.Entry) bool { return e == nil || e.Kind == fsx.File }
	content := isFile(b) && isFile(a)
	if content && b != nil && a != nil && b.Size == a.Size {
		same, err := d.st.Same(&store.Entry{Kind: b.Kind, Size: b.Size, Object: b.Object, Hash: b.Hash},
			&store.Entry{Kind: a.Kind, Size: a.Size, Hash: a.Hash, Unreadable: a.Unreadable})
		if err != nil {
			return err
		}
		if same {
			content = false
			if len(notes) == 0 {
				notes = append(notes, "only the modification time")
			}
		}
	}
	if content {
		var note string
		var err error
		if old, now, note, err = d.load(c); err != nil {
			return err
		}
		if note != "" {
			notes = append(notes, note)
		}
		lines = old != nil && now != nil
	}
	head := d.paint(code, letter) + "  " + name
	if lines {
		hunks, plus, minus := diffLines(split(old), split(now))
		if plus+minus == 0 && len(old) != len(now) && len(notes) == 0 {
			notes = append(notes, "only the newline at the end")
		}
		if plus+minus > 0 {
			head += "  " + d.paint("32", fmt.Sprintf("+%d", plus)) + " " + d.paint("31", fmt.Sprintf("-%d", minus))
		}
		if len(notes) > 0 {
			head += "  (" + strings.Join(notes, ", ") + ")"
		}
		fmt.Fprintln(d.out, head)
		if !d.stat {
			d.print(hunks)
		}
		return nil
	}
	if len(notes) > 0 {
		head += "  (" + strings.Join(notes, ", ") + ")"
	}
	fmt.Fprintln(d.out, head)
	return nil
}

// load returns both contents, or a note why they cannot be shown.
func (d *differ) load(c *store.Change) (old, now []byte, note string, err error) {
	old, now = []byte{}, []byte{}
	if c.Before != nil {
		if c.Before.Size > diffLimit {
			return nil, nil, sizes(c), nil
		}
		if old, err = os.ReadFile(d.st.Object(c.Before.Object)); err != nil {
			return nil, nil, "", err
		}
	}
	if c.After != nil {
		if c.After.Size > diffLimit {
			return nil, nil, sizes(c), nil
		}
		f := d.fs[c.Root]
		if f == nil {
			return nil, nil, "gone since the run", nil
		}
		in, _, err := f.Open(string(c.Path))
		if err == nil {
			now, err = io.ReadAll(io.LimitReader(in, diffLimit+1))
			in.Close()
		} else {
			note = "gone since the run"
		}
		// The output may go to a pipe that ends undocmd at any time.
		if rerr := f.Relock(); rerr != nil {
			return nil, nil, "", rerr
		}
		if note != "" {
			return nil, nil, note, nil
		}
		if err != nil {
			return nil, nil, "", err
		}
		if h, _ := store.HashReader(bytes.NewReader(now)); h != c.After.Hash {
			note = "edited again after the run; showing the current content"
			if len(now) > diffLimit {
				return nil, nil, "edited again after the run", nil
			}
		}
	}
	if binary(old) || binary(now) {
		return nil, nil, strings.TrimPrefix(note+", binary, "+sizes(c), ", "), nil
	}
	return old, now, note, nil
}

func sizes(c *store.Change) string {
	switch {
	case c.Before == nil:
		return snapshot.Size(c.After.Size)
	case c.After == nil:
		return snapshot.Size(c.Before.Size)
	}
	return snapshot.Size(c.Before.Size) + " became " + snapshot.Size(c.After.Size)
}

func binary(b []byte) bool { return bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) }

func split(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	return strings.SplitAfter(strings.TrimSuffix(string(b), "\n"), "\n")
}

type hunkLine struct {
	op   byte // ' ', '+', '-' or '@'
	text string
}

func (d *differ) print(lines []hunkLine) {
	for _, l := range lines {
		text := strings.TrimRight(l.text, "\n")
		if d.safe {
			// Keep escape sequences in files from controlling the terminal.
			text = tame(text)
		}
		s := "    " + string(l.op) + text
		switch l.op {
		case '+':
			s = d.paint("32", s)
		case '-':
			s = d.paint("31", s)
		case '@':
			s = d.paint("36", "    "+text)
		}
		fmt.Fprintln(d.out, s)
	}
}

// tame replaces control characters.
func tame(text string) string {
	return strings.Map(func(r rune) rune {
		if (r < 32 && r != '\t') || (r >= 0x7f && r < 0xa0) {
			return '\uFFFD'
		}
		return r
	}, text)
}

// diffLines compares two files with Myers' algorithm and returns hunks with
// three lines of context.
func diffLines(a, b []string) (out []hunkLine, plus, minus int) {
	key := func(s string) string { return strings.TrimSuffix(s, "\n") }
	pre := 0
	for pre < len(a) && pre < len(b) && key(a[pre]) == key(b[pre]) {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && key(a[len(a)-1-suf]) == key(b[len(b)-1-suf]) {
		suf++
	}
	var all []hunkLine
	add := func(op byte, lines []string) {
		for _, l := range lines {
			all = append(all, hunkLine{op, l})
		}
	}
	add(' ', a[:pre])
	all = append(all, myers(a[pre:len(a)-suf], b[pre:len(b)-suf], key)...)
	add(' ', a[len(a)-suf:])

	const context = 3
	near := make([]bool, len(all))
	for i, l := range all {
		if l.op == ' ' {
			continue
		}
		if l.op == '+' {
			plus++
		} else {
			minus++
		}
		for j := max(0, i-context); j <= min(len(all)-1, i+context); j++ {
			near[j] = true
		}
	}
	la, lb := 1, 1
	for i, l := range all {
		if near[i] {
			if i == 0 || !near[i-1] {
				out = append(out, hunkLine{'@', fmt.Sprintf("@@ line %d, now %d @@", la, lb)})
			}
			out = append(out, l)
		}
		if l.op != '+' {
			la++
		}
		if l.op != '-' {
			lb++
		}
	}
	return out, plus, minus
}

func myers(a, b []string, key func(string) string) []hunkLine {
	var out []hunkLine
	const limit = 1500 // beyond this, show a full replacement
	n, m := len(a), len(b)
	v := map[int]int{1: 0}
	var trace []map[int]int
	found := false
search:
	for d := 0; d <= n+m && d <= limit; d++ {
		step := make(map[int]int, d+1)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[k-1] < v[k+1]) {
				x = v[k+1]
			} else {
				x = v[k-1] + 1
			}
			y := x - k
			for x < n && y < m && key(a[x]) == key(b[y]) {
				x, y = x+1, y+1
			}
			v[k], step[k] = x, x
			if x >= n && y >= m {
				trace, found = append(trace, step), true
				break search
			}
		}
		trace = append(trace, step)
	}
	if !found {
		for _, l := range a {
			out = append(out, hunkLine{'-', l})
		}
		for _, l := range b {
			out = append(out, hunkLine{'+', l})
		}
		return out
	}
	x, y := n, m
	for d := len(trace) - 1; d > 0; d-- {
		prev := trace[d-1]
		k := x - y
		pk := k - 1
		up, okUp := prev[k+1]
		left, okLeft := prev[k-1]
		if k == -d || (k != d && okUp && (!okLeft || left < up)) {
			pk = k + 1
		}
		start := prev[pk] // where the common lines after this edit begin
		if pk == k-1 {
			start++
		}
		for x > start {
			out = append(out, hunkLine{' ', a[x-1]})
			x, y = x-1, y-1
		}
		if pk == k+1 {
			out = append(out, hunkLine{'+', b[y-1]})
			y--
		} else {
			out = append(out, hunkLine{'-', a[x-1]})
			x--
		}
	}
	for x > 0 {
		out = append(out, hunkLine{' ', a[x-1]})
		x--
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}
