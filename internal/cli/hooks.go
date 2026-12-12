package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

// hookInput is the part of Claude Code's hook JSON pigeonhole reads.
type hookInput struct {
	SessionID      string          `json:"session_id"`
	AgentID        string          `json:"agent_id"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	StopHookActive bool            `json:"stop_hook_active"`
}

var hookEventNames = map[string]string{
	"session-start": "SessionStart",
	"prompt":        "UserPromptSubmit",
	"post-tool":     "PostToolUse",
	"pre-tool":      "PreToolUse",
	"stop":          "Stop",
	"session-end":   "SessionEnd",
}

var editTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true}

// Hook runs one Claude Code hook. It always returns 0 and is quiet on
// failure: a broken pigeonhole must never block the user's session. It
// prints only names, counts and already-sanitized status lines, never a
// message body. Mail is untrusted input and enters context through the
// skill's read step, where it is framed as coming from a peer.
func (a *App) Hook(args []string) (code int) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			if a.Getenv("PIGEONHOLE_DEBUG") != "" {
				fmt.Fprintf(a.Stderr, "pigeonhole hook panic: %v\n", r)
			}
			code = 0
		}
	}()
	event := ""
	if len(args) > 0 {
		event = args[0]
	}
	// Drain stdin before anything else: a hook that exits without reading it
	// can leave the client blocked writing to us.
	raw, _ := io.ReadAll(io.LimitReader(a.Stdin, 64<<20))
	if _, ok := hookEventNames[event]; !ok {
		return 0
	}
	var in hookInput
	_ = json.Unmarshal(raw, &in) // a malformed payload is treated as empty
	in.SessionID = store.SanitizeSession(in.SessionID)

	w := a.me()
	if !w.InGit {
		return 0 // a scratch directory is not an agent workspace
	}
	var s *store.Store
	var err error
	// Hooks wait a few hundred milliseconds for the database, not seconds:
	// when it is busy they skip quietly and the next hook catches up.
	if event == "session-start" {
		s, err = a.dbWith(store.HookOptions)
	} else {
		s, err = store.OpenExistingWith(a.Home, store.HookOptions)
		a.store = s
	}
	if err != nil || s == nil {
		a.debug(err)
		return 0
	}
	var out any
	switch event {
	case "session-start":
		out, err = a.hookSessionStart(s, w, in)
	case "prompt":
		out, err = a.mailNotice(s, w, in, "prompt")
	case "post-tool":
		out, err = a.hookPostTool(s, w, in)
	case "pre-tool":
		out, err = a.hookPreTool(s, w, in)
	case "stop":
		out, err = a.hookStop(s, w, in)
	case "session-end":
		_, err = s.EndSession(w.Name, in.SessionID, a.now())
	}
	a.debug(err)
	if out != nil {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false) // keep "<name>" readable in the transcript
		if enc.Encode(out) == nil {
			a.Stdout.Write(buf.Bytes())
		}
	}
	// Hook health: duration measured inside the process, so it excludes
	// process start and the launcher. One counter upsert, written after the
	// output and best effort; see store.RecordHook.
	a.debug(s.RecordHook(event, float64(time.Since(start).Microseconds())/1000, a.now()))
	return 0
}

func (a *App) debug(err error) {
	if err != nil && a.Getenv("PIGEONHOLE_DEBUG") != "" {
		fmt.Fprintf(a.Stderr, "pigeonhole hook: %v\n", err)
	}
}

type hookSpecific struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

type contextOut struct {
	HookSpecificOutput hookSpecific `json:"hookSpecificOutput"`
}

type blockOut struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func context(event, msg string) contextOut {
	return contextOut{hookSpecific{HookEventName: hookEventNames[event], AdditionalContext: msg}}
}

// hookSessionStart joins, keeps the stable symlink current, sweeps, and tells
// a fresh session about waiting mail and the top of the board.
func (a *App) hookSessionStart(s *store.Store, w identity.Who, in hookInput) (any, error) {
	now := a.now()
	// Session row and join in one transaction, so a concurrent session-end
	// never sees this worktree with no open session.
	if err := s.StartSession(w.Name, w.RepoKey, w.Top, in.SessionID, now); err != nil {
		return nil, err
	}
	a.ensureLink()
	if err := s.Sweep(w.Name, now); err != nil {
		a.debug(err)
	}
	// Whatever this session is told about is not announced again on the
	// first prompt.
	n, err := s.MarkAnnounced(w.Name, in.SessionID, now)
	if err != nil {
		return nil, err
	}
	board, err := a.boardLines()
	if err != nil {
		return nil, err
	}
	statused := 0
	var peers []string
	for i, l := range board {
		if strings.Contains(l, ":") { // names never contain ':'
			statused++
		}
		if i < 12 {
			peers = append(peers, clip(l, 70))
		}
	}
	list := strings.Join(peers, "; ")
	if len(board) > 12 {
		list += fmt.Sprintf("; and %d more", len(board)-12)
	}
	if n.Unread == 0 && list == "" {
		return nil, nil // no mail, nobody around: stay quiet
	}
	msg := fmt.Sprintf("pigeonhole: you are '%s'.", w.Name)
	if n.Unread > 0 {
		msg += fmt.Sprintf(" %d unread message(s). Invoke the pigeonhole skill to read and archive them before starting work.", n.Unread)
	}
	if list != "" {
		// The ask comes before the roster: behind twelve lines of other
		// people's work a request reads as a footnote.
		msg += " Run this now, before your first edit, and again when your scope grows: echo 'one line on what you are working on' | $HOME/.pigeonhole/bin/pigeonhole status"
		msg += " Live agents: " + list + "."
		if statused > 0 {
			msg += " If one of those lines touches a file you are about to change, tell that agent before you start: echo 'what you are about to change' | $HOME/.pigeonhole/bin/pigeonhole send <name>"
		}
	}
	return context("session-start", msg), nil
}

// ensureLink points $HOME/.pigeonhole/bin/pigeonhole at the launcher that
// ran this hook, so the skill can name one path that is right on every
// machine and survives plugin updates. The link is swapped atomically.
func (a *App) ensureLink() {
	target := a.Launcher
	if target == "" {
		return
	}
	link := filepath.Join(store.HoleDir(a.Home), "bin", "pigeonhole")
	if filepath.Dir(target) == filepath.Dir(link) {
		return // the launcher run as its own link: never link the link to itself
	}
	if cur, err := os.Readlink(link); err == nil && cur == target {
		return
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return
	}
	tmp := fmt.Sprintf("%s.tmp.%d", link, os.Getpid())
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
	}
}

// hookPostTool runs after every tool call: it turns the in-progress todo into
// the status, records edits, and announces new mail.
func (a *App) hookPostTool(s *store.Store, w identity.Who, in hookInput) (any, error) {
	switch {
	case in.ToolName == "TodoWrite":
		a.todoStatus(s, w, in)
	case editTools[in.ToolName]:
		if p := toolPath(in.ToolInput); p != "" {
			if rel, ok := identity.RelPath(w.Top, a.Cwd, p); ok {
				a.debug(s.Touch(w.Name, w.RepoKey, rel, a.now(), in.SessionID))
			}
		}
	}
	return a.mailNotice(s, w, in, "post-tool")
}

func toolPath(raw json.RawMessage) string {
	var ti struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	}
	if json.Unmarshal(raw, &ti) != nil {
		return ""
	}
	if ti.FilePath != "" {
		return ti.FilePath
	}
	return ti.NotebookPath
}

// todoStatus makes the in-progress todo the status. Agents rarely post a
// status when asked, but they do keep todo lists. A list with nothing in
// progress leaves the last status alone.
func (a *App) todoStatus(s *store.Store, w identity.Who, in hookInput) {
	var ti struct {
		Todos []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"todos"`
	}
	if json.Unmarshal(in.ToolInput, &ti) != nil {
		return
	}
	for _, t := range ti.Todos {
		if t.Status == "in_progress" {
			if utf8.RuneCountInString(strings.TrimSpace(t.Content)) >= 10 {
				a.debug(s.SetStatus(w.Name, w.RepoKey, w.Top, t.Content, in.SessionID, a.now()))
			}
			return
		}
	}
}

// mailNotice announces new mail once per arrival. It runs on every prompt
// and after every tool call, so the common case, nothing new, is two reads
// and no announcement. Around it the hook adds a session refresh at most
// every SessionTouch seconds and one hook_stats counter, the only writes.
func (a *App) mailNotice(s *store.Store, w identity.Who, in hookInput, channel string) (any, error) {
	// A subagent's context is not the one to tell, and announcing there
	// would use up the arrival.
	if in.AgentID != "" {
		return nil, nil
	}
	now := a.now()
	agent, maxID, err := s.PendingNotice(w.Name, func(ag *store.Agent) int64 { return ag.NotifiedID })
	if err != nil || agent == nil {
		return nil, err
	}
	if in.SessionID != "" && s.SessionSeen(w.Name, in.SessionID) < now-store.SessionTouch {
		a.debug(s.TouchSession(w.Name, in.SessionID, now)) // keeps a long session from looking crashed
	}
	if maxID == 0 {
		return nil, nil
	}
	n, err := s.ClaimNotice(w.Name, maxID, false, channel, in.SessionID, now)
	if err != nil || n == nil {
		return nil, err // nil: another hook announced it first
	}
	from, err := a.senderList(s, n.Senders)
	if err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("pigeonhole: new mail for %s. %d unread message(s) from %s. Invoke the pigeonhole skill to read and archive them before continuing.",
		w.Name, n.Unread, from)
	ev := "post-tool"
	if channel == "prompt" {
		ev = "prompt"
	}
	return context(ev, msg), nil
}

// senderList renders "name (working on: status); name". Names are folded to
// the safe set again here rather than trusted; status was sanitized on write.
func (a *App) senderList(s *store.Store, senders []string) (string, error) {
	var parts []string
	for _, f := range senders {
		f = identity.Sanitize(f)
		p := f
		if ag, err := s.Agent(f); err == nil && ag != nil && ag.Status != "" {
			p += " (working on: " + clip(store.SanitizeStatus(ag.Status), 60) + ")"
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "unknown", nil
	}
	return strings.Join(parts, "; "), nil
}

// hookStop blocks a stop once per arrival while mail is unread. It never
// blocks under stop_hook_active: either guard alone can trap an agent.
func (a *App) hookStop(s *store.Store, w identity.Who, in hookInput) (any, error) {
	if in.StopHookActive {
		return nil, nil
	}
	agent, maxID, err := s.PendingNotice(w.Name, func(ag *store.Agent) int64 { return ag.StopID })
	if err != nil || agent == nil || maxID == 0 {
		return nil, err
	}
	n, err := s.ClaimNotice(w.Name, maxID, true, "stop", in.SessionID, a.now())
	if err != nil || n == nil {
		return nil, err
	}
	return blockOut{Decision: "block", Reason: fmt.Sprintf(
		"pigeonhole: %d unread message(s) from other agents are waiting. Invoke the pigeonhole skill, read and archive them, and act on anything that changes your work before finishing.", n.Unread)}, nil
}

// hookPreTool warns, never blocks, before an edit of a file that a sibling
// worktree of the same repo edited recently or has claimed. Each peer edit
// and each claim is announced once.
func (a *App) hookPreTool(s *store.Store, w identity.Who, in hookInput) (any, error) {
	if !editTools[in.ToolName] && in.ToolName != "" {
		return nil, nil
	}
	p := toolPath(in.ToolInput)
	if p == "" {
		return nil, nil
	}
	rel, ok := identity.RelPath(w.Top, a.Cwd, p)
	if !ok {
		return nil, nil
	}
	if ag, err := s.Agent(w.Name); err != nil || ag == nil {
		return nil, err // never joined: no mailbox to warn on behalf of
	}
	now := a.now()
	var edits, claims []string
	hits, err := s.Touched(w.Name, w.RepoKey, rel, now-store.CollideAge)
	if err != nil {
		return nil, err
	}
	for _, h := range hits {
		first, err := s.MarkWarned(w.Name, h.Peer, "edit", w.RepoKey, rel, h.At)
		if err != nil || !first {
			continue
		}
		a.debug(s.Log("warn", w.Name, in.SessionID, 0, h.Peer, now))
		line := fmt.Sprintf("%s edited it %d min ago", identity.Sanitize(h.Peer), (now-h.At)/60)
		if h.Status != "" {
			line += " (working on: " + clip(store.SanitizeStatus(h.Status), 60) + ")"
		}
		edits = append(edits, line)
	}
	cs, err := s.ClaimsAgainst(w.Name, w.RepoKey, rel, now)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		first, err := s.MarkWarned(w.Name, c.Agent, "claim", w.RepoKey, c.RelPath, c.CreatedAt)
		if err != nil || !first {
			continue
		}
		a.debug(s.Log("warn", w.Name, in.SessionID, 0, c.Agent, now))
		line := fmt.Sprintf("%s has claimed %s until %s", identity.Sanitize(c.Agent), sanitizePath(c.RelPath), clock(c.ExpiresAt))
		if ag, err := s.Agent(c.Agent); err == nil && ag != nil && ag.Status != "" {
			line += " (working on: " + clip(store.SanitizeStatus(ag.Status), 60) + ")"
		}
		claims = append(claims, line)
	}
	if len(edits)+len(claims) == 0 {
		return nil, nil
	}
	base := sanitizePath(filepath.Base(p))
	var msg string
	if len(edits) > 0 {
		msg = fmt.Sprintf("pigeonhole: another worktree of this repo is editing %s. %s.", base, strings.Join(append(edits, claims...), "; "))
	} else {
		msg = fmt.Sprintf("pigeonhole: %s is claimed by another worktree of this repo. %s. A claim is advisory, not a lock.", base, strings.Join(claims, "; "))
	}
	msg += " If your change could conflict, tell them before you continue: echo what you are changing | $HOME/.pigeonhole/bin/pigeonhole send <name>"
	return context("pre-tool", msg), nil
}

// sanitizePath folds a path to [A-Za-z0-9._/-] before it reaches hook output.
func sanitizePath(p string) string {
	b := []byte(p)
	for i, c := range b {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' || c == '/') {
			b[i] = '-'
		}
	}
	return string(b)
}
