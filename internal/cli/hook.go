//go:build linux || darwin

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/Richie11747/undocmd/internal/fsx"
	"github.com/Richie11747/undocmd/internal/store"
)

// hookInput is what Claude Code sends to a hook. See
// https://code.claude.com/docs/en/hooks
type hookInput struct {
	Session    string `json:"session_id"`
	Cwd        string `json:"cwd"`
	Event      string `json:"hook_event_name"`
	Prompt     string `json:"prompt"`
	Tool       string `json:"tool_name"`
	Background []struct {
		Type string `json:"type"`
	} `json:"background_tasks"`
}

type hookOutput struct {
	Message string       `json:"systemMessage,omitempty"` // for the user
	More    *hookContext `json:"hookSpecificOutput,omitempty"`
}

type hookContext struct {
	Event   string `json:"hookEventName"`
	Context string `json:"additionalContext"` // for Claude
}

// harmlessTools cannot change files themselves. Every other tool, including
// those that do not exist yet, needs a snapshot first. The tools of a subagent
// come here one by one, so starting one is harmless.
var harmlessTools = map[string]bool{}

func init() {
	for _, t := range strings.Fields(`Agent AskUserQuestion CronCreate CronDelete CronList EnterPlanMode ExitPlanMode
		Glob Grep LSP ListAgents ListMcpResourcesTool Read ReadMcpResourceTool ScheduleWakeup SendMessage Skill
		SubagentHandback Task TaskCreate TaskGet TaskList TaskOutput TaskStop TaskUpdate TodoWrite ToolSearch
		WaitForMcpServers WebFetch WebSearch`) {
		harmlessTools[t] = true
	}
}

// hookBlock is the exit code that stops the tool call.
const hookBlock = 2

// hook is started by the agent, not by people. See setup.go for the events.
func hook(args []string) int {
	if len(args) != 1 || args[0] != "claude" {
		warn("this command is started by hooks; see undocmd setup")
		return 1
	}
	in := &hookInput{}
	b, err := io.ReadAll(os.Stdin)
	if err == nil {
		err = json.Unmarshal(b, in)
	}
	if err == nil && (in.Session == "" || in.Event == "") {
		err = errors.New("the session or the event is missing")
	}
	if err != nil {
		warn("cannot understand what Claude Code sent: %v", err)
		return 1
	}
	var out hookOutput
	switch in.Event {
	case "PreToolUse", "PreSkillShellCommand":
		if harmlessTools[in.Tool] {
			return 0
		}
		if out.Message, err = beforeTool(in); err != nil {
			warn("this was NOT run, because the snapshot of the folder could not be made: %v", err)
			warn("only the user can fix this; undocmd setup claude --remove turns the protection off")
			return hookBlock
		}
	case "UserPromptSubmit":
		var news string
		if news, err = newPrompt(in); news != "" {
			out.More = &hookContext{Event: in.Event, Context: news}
		}
	case "Stop":
		for _, t := range in.Background {
			// Other agents may still be changing files. A shell command is
			// more likely a server that runs until the end.
			if t.Type != "shell" && t.Type != "monitor" {
				return 0
			}
		}
		out.Message, err = endPrompt(in.Session)
	case "StopFailure", "Interrupt", "SessionEnd":
		_, err = endPrompt(in.Session) // nobody would see a message
	}
	if err != nil {
		warn("%v", err)
		return 1
	}
	if out.Message != "" || out.More != nil {
		if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
			return 1
		}
	}
	return 0
}

// newPrompt remembers what the user asked for. The snapshot waits until a tool
// needs it, so questions cost nothing. It returns what Claude has to know.
func newPrompt(in *hookInput) (news string, err error) {
	st, err := open()
	if err != nil {
		return "", err
	}
	defer st.Unlock()
	// Nobody said that the previous prompt ended, for example because the user
	// interrupted it.
	if _, err := finishOpen(st, in.Session); err != nil {
		return "", err
	}
	s := st.LoadSession(in.Session)
	if p := promptText(in.Prompt); p != "" {
		s.Prompt = store.Raw(p)
	}
	s.Warned = false
	all, err := st.List()
	if err != nil {
		return "", err
	}
	if news, err = undoNews(st, all, in.Session, s); err != nil {
		return "", err
	}
	return news, st.SaveSession(in.Session, s)
}

// promptText shortens a prompt to one line. Editors put notes in tags in front
// of what the user wrote.
func promptText(p string) string {
	for {
		p = strings.TrimSpace(p)
		if !strings.HasPrefix(p, "<") {
			break
		}
		name := p[1:]
		if i := strings.IndexAny(name, " >\n"); i > 0 {
			name = name[:i]
		}
		end := "</" + name + ">"
		i := strings.Index(p, end)
		if i < 0 || name == "" {
			break
		}
		p = p[i+len(end):]
	}
	p = strings.Join(strings.Fields(strings.ToValidUTF8(p, "?")), " ")
	const most = 200
	if r := []rune(p); len(r) > most {
		p = string(r[:most])
	}
	return p
}

// undoNews tells Claude about its work that the user took back, or brought
// back again, since the last prompt. Otherwise it would go on as if the files
// were still the way it left them.
func undoNews(st *store.Store, all []*store.Meta, session string, s *store.Session) (string, error) {
	runs, undos := map[int]*store.Meta{}, map[int]*store.Meta{}
	for _, m := range all {
		if m.Kind == store.KindRun && m.Session == session {
			runs[m.ID] = m
		}
	}
	var out []string
	for i := len(all) - 1; i >= 0; i-- {
		u := all[i]
		m := runs[u.Target]
		if u.Kind != store.KindUndo || m == nil || u.Status != store.StatusDone {
			continue
		}
		undos[u.ID] = u
		if _, known := s.Told[u.ID]; known {
			continue
		}
		s.Told[u.ID] = u.Target
		changes, err := st.Changes(u.ID)
		if err != nil {
			return "", err
		}
		if u.Fix != "" {
			out = append(out, fmt.Sprintf("The user ran \"undocmd fix\", because %q failed since the prompt %q. Only the part of its changes that broke it was taken back, in: %s. Everything else is still in place. Do not make the same change again without checking that command.",
				string(u.Fix), promptOf(m), paths(u, changes)))
			continue
		}
		out = append(out, fmt.Sprintf("The user ran \"undocmd undo\". These files are now as they were before the prompt %q: %s.",
			promptOf(m), paths(u, changes)))
	}
	var gone []int
	for id := range s.Told {
		if undos[id] == nil {
			gone = append(gone, id)
		}
	}
	sort.Ints(gone)
	for _, id := range gone {
		// Undos also go away when they are too old, but then the run stays undone.
		if m := runs[s.Told[id]]; m != nil && !m.Undone && !partly(all, m) {
			out = append(out, fmt.Sprintf("The user ran \"undocmd redo\". The changes made for the prompt %q are in place again.", promptOf(m)))
		}
		delete(s.Told, id)
	}
	if len(out) == 0 {
		return "", nil
	}
	return strings.Join(out, "\n") + "\nFile contents seen earlier in this conversation may be out of date.", nil
}

// partly reports whether some files of m are still undone.
func partly(all []*store.Meta, m *store.Meta) bool {
	for _, u := range all {
		if u.Kind == store.KindUndo && u.Target == m.ID {
			return true
		}
	}
	return false
}

func promptOf(m *store.Meta) string {
	if len(m.Args) == 0 {
		return ""
	}
	return string(m.Args[0])
}

func paths(u *store.Meta, changes []store.Change) string {
	const most = 30
	var names []string
	for i, c := range changes {
		if i == most {
			names = append(names, fmt.Sprintf("and %d more", len(changes)-most))
			break
		}
		names = append(names, place(u.Roots, c.Root, string(c.Path)))
	}
	return strings.Join(names, ", ")
}

// openPrompt finds the prompt that a session is working on.
func openPrompt(all []*store.Meta, session string) *store.Meta {
	for _, m := range all {
		if m.Kind == store.KindRun && m.Session == session && m.Open() {
			return m
		}
	}
	return nil
}

// beforeTool takes the snapshot, unless this prompt already has one. Tools can
// run side by side, so the others wait for the lock until it is complete.
func beforeTool(in *hookInput) (message string, err error) {
	home, err := store.Location()
	if err != nil {
		return "", err
	}
	// Claude can change folders, but the project is where it was started.
	dir := os.Getenv("CLAUDE_PROJECT_DIR")
	if dir == "" {
		dir = in.Cwd
	}
	if dir, err = fsx.Resolve(dir); err != nil {
		return "", err
	}
	st, err := open()
	if err != nil {
		return "", err
	}
	defer st.Unlock()
	all, err := st.List()
	if err != nil {
		return "", err
	}
	if openPrompt(all, in.Session) != nil {
		return "", nil
	}
	s := st.LoadSession(in.Session)
	if err := outside(home, dir); errors.Is(err, errStorage) {
		// Refusing every tool would make Claude useless in the home folder.
		// The user has to know, once per prompt.
		if s.Warned {
			return "", nil
		}
		s.Warned = true
		return fmt.Sprintf("undocmd: NOT protected: %v", err), st.SaveSession(in.Session, s)
	} else if err != nil {
		return "", err
	}
	// For example a worktree elsewhere.
	var watch []string
	if cwd, err := fsx.Resolve(in.Cwd); err == nil && in.Cwd != "" {
		if _, in := fsx.Within(dir, cwd); !in && outside(home, cwd) == nil {
			watch = append(watch, cwd)
		}
	}
	m := &store.Meta{Dir: store.Raw(dir), Agent: "claude", Session: in.Session}
	m.Parent, _ = strconv.Atoi(os.Getenv(parentEnv))
	if s.Prompt != "" {
		m.Args = []store.Raw{s.Prompt}
	}
	_, err = capture(st, m, home, watch)
	return "", err
}

// endPrompt records what changed since the snapshot.
func endPrompt(session string) (message string, err error) {
	st, err := open()
	if err != nil {
		return "", err
	}
	defer st.Unlock()
	m, err := finishOpen(st, session)
	if err != nil || m == nil || m.Empty {
		return "", err
	}
	return fmt.Sprintf("undocmd: %s. To go back, type: ! undocmd undo %d --yes", counts(m), m.ID), nil
}

func finishOpen(st *store.Store, session string) (*store.Meta, error) {
	all, err := st.List()
	if err != nil {
		return nil, err
	}
	m := openPrompt(all, session)
	if m == nil {
		return nil, nil
	}
	before, err := st.Before(m.ID)
	if err != nil {
		return nil, err
	}
	if err := finish(st, m, before, 0); err != nil {
		return nil, fmt.Errorf("cannot record what changed: %w", err)
	}
	return m, nil
}
