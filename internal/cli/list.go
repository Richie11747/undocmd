//go:build linux || darwin

package cli

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Richie11747/undocmd/internal/snapshot"
	"github.com/Richie11747/undocmd/internal/store"
)

// exitUnknown marks a run whose undocmd was killed before the command ended.
const exitUnknown = -1

func command(m *store.Meta) string {
	if m.Agent != "" {
		text := "(no text)"
		if len(m.Args) > 0 {
			text = show(string(m.Args[0]))
		}
		return clip(m.Agent + ": " + text)
	}
	parts := make([]string, len(m.Args))
	for i, a := range m.Args {
		parts[i] = show(string(a))
		if strings.ContainsAny(parts[i], " \t") && !strings.HasPrefix(parts[i], `"`) {
			parts[i] = strconv.Quote(parts[i])
		}
	}
	return clip(strings.Join(parts, " "))
}

func clip(text string) string {
	s := []rune(text)
	if len(s) > 60 {
		s = append(s[:57], []rune("...")...)
	}
	return string(s)
}

func when(ns int64) string {
	t := time.Unix(0, ns)
	switch d := time.Since(t); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return t.Format("2006-01-02 15:04")
}

func listCmd(args []string) error {
	if _, err := parse(args, false, nil, nil); err != nil {
		return err
	}
	st, err := store.Open()
	if err != nil {
		return err
	}
	all, err := st.List()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 8, 2, ' ', 0)
	n := 0
	for _, m := range all {
		if m.Kind != store.KindRun || m.Empty {
			continue
		}
		if n++; n == 1 {
			fmt.Fprintln(w, "ID\tWHEN\tSTATUS\tCHANGES\tFOLDER\tCOMMAND OR PROMPT")
		}
		status, changes := "exit "+strconv.Itoa(m.Exit), counts(m)
		if m.Exit == exitUnknown {
			status = "interrupted"
		}
		if m.Status != store.StatusDone {
			status, changes = "interrupted", "unknown"
			if m.Active() {
				status = "running"
			}
		}
		if m.Agent != "" {
			if status = "done"; m.Open() {
				status = "not finished"
			}
		}
		if m.Undone {
			status = "undone"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", m.ID, when(m.Started), status, changes, show(string(m.Dir)), command(m))
	}
	if n == 0 {
		fmt.Println("No runs yet. Start with: undocmd run COMMAND")
	}
	return w.Flush()
}

func gcCmd(args []string) error {
	o, err := parse(args, false, nil, []string{"--keep"})
	if err != nil {
		return err
	}
	st, err := open()
	if err != nil {
		return err
	}
	defer st.Unlock()
	keep, prompts := st.Config.Keep, st.Config.KeepPrompts
	if v := o.values["--keep"]; len(v) > 0 {
		if keep, err = strconv.Atoi(v[len(v)-1]); err != nil || keep < 0 {
			return usageError("--keep needs a number, 0 or more")
		}
		prompts = keep
	}
	n, err := st.GC(keep, prompts)
	if err != nil {
		return err
	}
	if keep == 0 {
		if err := st.ForgetSessions(); err != nil {
			return err
		}
	}
	size, err := st.Usage()
	if err != nil {
		return err
	}
	fmt.Printf("Deleted %s, kept the last %d. Snapshots hold %s of file contents.\n",
		plural(n, "run", "runs"), keep, snapshot.Size(size))
	return nil
}
