package cli

import (
	"bytes"
	ctxpkg "context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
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
// failure: a broken pigeonhole or an unreachable hub must never block the
// user's session. It prints only names, counts and already-sanitized status
// lines, never a message body. Mail is untrusted input and enters context
// through the skill's read step, where it is framed as coming from a peer.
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
		out, err = a.mailNotice(s, w, in, "prompt", 0)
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

// debug2 is debug for a call that also returns a value nobody needs.
func (a *App) debug2(_ bool, err error) { a.debug(err) }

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
	SystemMessage      string        `json:"systemMessage,omitempty"`
	HookSpecificOutput *hookSpecific `json:"hookSpecificOutput,omitempty"`
}

type blockOut struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func addContext(event, msg string) contextOut {
	return contextOut{HookSpecificOutput: &hookSpecific{HookEventName: hookEventNames[event], AdditionalContext: msg}}
}

// notConfigured is what session-start shows the user when there is no hub
// token: one line, once per session, and nothing from the other hooks.
const notConfigured = "pigeonhole: hub not configured, run pigeonhole hub login"

// hubUnread asks the hub for this worktree's unread count with a hook's
// one-second deadline, and on success sends anything queued in the outbox,
// within one more second. Every failure is returned for the debug log only.
func (a *App) hubUnread(c *hub.Client, s *store.Store) (*hub.Unread, error) {
	ctx, cancel := ctxpkg.WithTimeout(ctxpkg.Background(), hookTimeout)
	u, err := c.Unread(ctx, a.as())
	cancel()
	if err != nil {
		return nil, err
	}
	if s.HasQueued() {
		_, ferr := a.flush(c, s, hookTimeout)
		if !errors.Is(ferr, errLeaseBusy) {
			a.debug(ferr)
		}
	}
	return u, nil
}

// senders renders the hub's sender names for hook output: folded to the
// hub's safe alphabet again rather than trusted, at most five.
func senders(from []string) string {
	var out []string
	seen := map[string]bool{}
	for _, f := range from {
		f = hub.Name(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	if len(out) == 0 {
		return "another agent"
	}
	if len(out) > 5 {
		return strings.Join(out[:5], ", ") + fmt.Sprintf(" and %d more", len(out)-5)
	}
	return strings.Join(out, ", ")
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
	var out contextOut
	unread, from := 0, ""
	if c, err := a.hubClient(); err != nil {
		out.SystemMessage = notConfigured
	} else if u, err := a.hubUnread(c, s); err != nil {
		a.debug(err) // unreachable: the board still gets shown
	} else {
		a.debug2(s.ClaimCheck(w.Name, now, 0))
		// Whatever this session is told about is not announced again on
		// the first prompt.
		if u.Unread > 0 {
			unread, from = u.Unread, senders(u.From)
			a.debug(s.MarkAnnounced(w.Name, u.NewestID))
		}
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
	if unread == 0 && list == "" {
		if out.SystemMessage != "" {
			return out, nil
		}
		return nil, nil // no mail, nobody around: stay quiet
	}
	msg := fmt.Sprintf("pigeonhole: you are '%s'.", w.Name)
	if unread > 0 {
		msg += fmt.Sprintf(" %d unread message(s) from %s. Invoke the pigeonhole skill to read and archive them before starting work.", unread, from)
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
	out.HookSpecificOutput = addContext("session-start", msg).HookSpecificOutput
	return out, nil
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
	return a.mailNotice(s, w, in, "post-tool", postToolGap)
}

// postToolGap is how often, at most, the post-tool hook asks the hub. It runs
// after every tool call of every session, so it shares one check a minute
// per worktree; the prompt and stop hooks always ask.
const postToolGap = 60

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
				old, _ := s.Agent(w.Name)
				a.debug(s.SetStatus(w.Name, w.RepoKey, w.Top, t.Content, in.SessionID, a.now()))
				if st := store.SanitizeStatus(t.Content); old == nil || old.Status != st {
					a.postStatus(st, hookTimeout)
				}
			}
			return
		}
	}
}

// mailNotice announces new mail once per arrival. The common case on the
// post-tool path is a check inside the last minute: one agent row read and
// no request. Otherwise it asks the hub with a one-second deadline, and an
// error or a timeout is silence.
func (a *App) mailNotice(s *store.Store, w identity.Who, in hookInput, channel string, minGap int64) (any, error) {
	// A subagent's context is not the one to tell, and announcing there
	// would use up the arrival.
	if in.AgentID != "" {
		return nil, nil
	}
	now := a.now()
	ag, err := s.Agent(w.Name)
	if err != nil || ag == nil {
		return nil, err
	}
	if in.SessionID != "" && s.SessionSeen(w.Name, in.SessionID) < now-store.SessionTouch {
		a.debug(s.TouchSession(w.Name, in.SessionID, now)) // keeps a long session from looking crashed
	}
	if minGap > 0 && ag.CheckedAt > now-minGap {
		return nil, nil
	}
	c, err := a.hubClient()
	if err != nil {
		return nil, nil // not configured: session-start already said so
	}
	if ok, err := s.ClaimCheck(w.Name, now, minGap); err != nil || !ok {
		return nil, err // another hook checked within the gap
	}
	u, err := a.hubUnread(c, s)
	if err != nil || u.Unread == 0 || u.NewestID <= 0 {
		return nil, err
	}
	won, err := s.ClaimNotice(w.Name, u.NewestID, false)
	if err != nil || !won {
		return nil, err // already announced, or another hook announced it first
	}
	msg := fmt.Sprintf("pigeonhole: new mail for %s. %d unread message(s) from %s. Invoke the pigeonhole skill to read and archive them before continuing.",
		w.Name, u.Unread, senders(u.From))
	return addContext(channel, msg), nil
}

// hookStop blocks a stop once per arrival while mail is unread. It never
// blocks under stop_hook_active: either guard alone can trap an agent.
func (a *App) hookStop(s *store.Store, w identity.Who, in hookInput) (any, error) {
	if in.StopHookActive {
		return nil, nil
	}
	if ag, err := s.Agent(w.Name); err != nil || ag == nil {
		return nil, err
	}
	c, err := a.hubClient()
	if err != nil {
		return nil, nil
	}
	a.debug2(s.ClaimCheck(w.Name, a.now(), 0))
	u, err := a.hubUnread(c, s)
	if err != nil || u.Unread == 0 || u.NewestID <= 0 {
		return nil, err
	}
	won, err := s.ClaimNotice(w.Name, u.NewestID, true)
	if err != nil || !won {
		return nil, err
	}
	return blockOut{Decision: "block", Reason: fmt.Sprintf(
		"pigeonhole: %d unread message(s) from %s are waiting. Invoke the pigeonhole skill, read and archive them, and act on anything that changes your work before finishing.",
		u.Unread, senders(u.From))}, nil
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
	return addContext("pre-tool", msg), nil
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
