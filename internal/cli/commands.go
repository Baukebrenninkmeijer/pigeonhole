package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

func (a *App) join() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	if err := s.Join(w.Name, w.RepoKey, w.Top, a.session(), a.now()); err != nil {
		return fmt.Errorf("cannot create mailbox: %w", err)
	}
	fmt.Fprintln(a.Stdout, w.Name)
	return nil
}

func (a *App) peers() error {
	live, err := a.live()
	if err != nil {
		return err
	}
	me := a.me().Name
	for _, p := range live {
		if p.Name != me {
			fmt.Fprintln(a.Stdout, p.Name)
		}
	}
	return nil
}

func (a *App) live() ([]store.Agent, error) {
	s, err := a.db()
	if err != nil {
		return nil, err
	}
	return s.Live(a.now())
}

// boardLines ranks the roster: same repo before other repos, and within
// each, an agent with a status before a bare name. A bare sibling worktree
// outranks a statused stranger, because the sibling is the one you can
// collide with. Within a tier, the most recent join comes first. The
// session-start hook prints the first twelve of these and must not re-sort.
func (a *App) boardLines() ([]string, error) {
	live, err := a.live()
	if err != nil {
		return nil, err
	}
	w := a.me()
	var tiers [4][]string
	for _, p := range live {
		if p.Name == w.Name {
			continue
		}
		t := 2
		if w.Repo != "" && strings.HasPrefix(p.Name, w.Repo+"-") {
			t = 0
		}
		line := p.Name
		if p.Status != "" {
			line += ": " + p.Status
		} else {
			t++
		}
		tiers[t] = append(tiers[t], line)
	}
	var out []string
	for _, t := range tiers {
		out = append(out, t...)
	}
	return out, nil
}

func (a *App) board() error {
	lines, err := a.boardLines()
	if err != nil {
		return err
	}
	for _, l := range lines {
		fmt.Fprintln(a.Stdout, l)
	}
	return nil
}

func (a *App) status(args []string) error {
	text := strings.Join(args, " ")
	if len(args) == 0 {
		in, err := a.readStdin(64 * 1024)
		if err != nil {
			return err
		}
		text = in
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	if err := s.SetStatus(w.Name, w.RepoKey, w.Top, text, a.session(), a.now()); err != nil {
		return fmt.Errorf("write failed: %w", err)
	}
	return a.board()
}

// check prints unread message ids, oldest first, one per line. Nothing
// printed means no mail.
func (a *App) check() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	ms, err := s.Unread(a.me().Name)
	if err != nil {
		return err
	}
	for _, m := range ms {
		fmt.Fprintln(a.Stdout, m.ID)
	}
	return nil
}

func (a *App) inbox() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	ms, err := s.Unread(a.me().Name)
	if err != nil {
		return err
	}
	now := a.now()
	for _, m := range ms {
		flag := " "
		if m.ReadAt == 0 {
			flag = "*"
		}
		line := fmt.Sprintf("%s %-5d %-28s %6s ago", flag, m.ID, m.From, ago(now-m.CreatedAt))
		if m.ThreadID != m.ID {
			line += fmt.Sprintf("  thread %d", m.ThreadID)
		}
		if m.Subject != "" {
			line += "  " + m.Subject
		}
		fmt.Fprintln(a.Stdout, line)
	}
	return nil
}

// resolve turns an argument into a message id. It accepts an id, #id, or the
// path of a message migrated from the shell version, so a path an agent saw
// before the upgrade still works. Paths are looked up by name in the
// caller's own mailbox only; nothing is ever read from the filesystem.
func (a *App) resolve(arg string) (int64, error) {
	if strings.Contains(arg, "..") {
		return 0, fmt.Errorf("path may not contain '..': %s", arg)
	}
	if id, err := strconv.ParseInt(strings.TrimPrefix(arg, "#"), 10, 64); err == nil && id > 0 {
		return id, nil
	}
	if strings.HasSuffix(arg, ".md") {
		s, err := a.db()
		if err != nil {
			return 0, err
		}
		id, err := s.ByLegacyName(a.me().Name, filepath.Base(arg))
		if err != nil {
			return 0, err
		}
		if id > 0 {
			return id, nil
		}
	}
	return 0, fmt.Errorf("not your message: %s", arg)
}

func (a *App) printMsg(m store.Message) {
	fmt.Fprintf(a.Stdout, "---\nid: %d\nfrom: %s\nto: %s\nat: %s\nthread: %d\n", m.ID, m.From, m.To, iso(m.CreatedAt), m.ThreadID)
	if m.ReplyTo > 0 {
		fmt.Fprintf(a.Stdout, "in-reply-to: %d\n", m.ReplyTo)
	}
	if m.Subject != "" {
		fmt.Fprintf(a.Stdout, "subject: %s\n", m.Subject)
	}
	if m.ArchivedAt > 0 {
		fmt.Fprintf(a.Stdout, "archived: %s\n", iso(m.ArchivedAt))
	}
	body := m.Body
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	fmt.Fprintf(a.Stdout, "---\n\n%s", body)
}

// read prints messages and marks the caller's own as read. With no ids it
// prints all unread mail. You may read mail you received or sent, never a
// peer's.
func (a *App) read(args []string) error {
	s, err := a.db()
	if err != nil {
		return err
	}
	me := a.me().Name
	var ms []store.Message
	if len(args) == 0 {
		if ms, err = s.Unread(me); err != nil {
			return err
		}
	}
	for _, arg := range args {
		id, err := a.resolve(arg)
		if err != nil {
			return err
		}
		m, err := s.Message(id)
		if err != nil {
			return err
		}
		if m == nil || (m.To != me && m.From != me) {
			return fmt.Errorf("not your message: %s", arg)
		}
		ms = append(ms, *m)
	}
	for i, m := range ms {
		if i > 0 {
			fmt.Fprintln(a.Stdout)
		}
		a.printMsg(m)
		if m.To == me {
			if err := s.MarkRead(m.ID, me, a.session(), a.now()); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseSubject(args []string) (rest []string, subject string, err error) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-s", "--subject":
			if i+1 >= len(args) {
				return nil, "", errors.New("-s needs a subject")
			}
			subject = args[i+1]
			i++
		default:
			if v, ok := strings.CutPrefix(args[i], "--subject="); ok {
				subject = v
				continue
			}
			rest = append(rest, args[i])
		}
	}
	return rest, subject, nil
}

func (a *App) send(args []string) error {
	rest, subject, err := parseSubject(args)
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return usageError("send <recipient> [-s subject]  (body on stdin)")
	}
	return a.deliver(identity.Sanitize(rest[0]), subject, 0)
}

func (a *App) deliver(to, subject string, replyTo int64) error {
	s, err := a.db()
	if err != nil {
		return err
	}
	body, err := a.readStdin(store.MaxBody)
	if err != nil {
		return err
	}
	id, err := s.Send(a.me().Name, to, subject, body, replyTo, a.now(), a.session())
	if errors.Is(err, store.ErrNoMailbox) {
		return fmt.Errorf("no mailbox '%s'; run 'board' to see who exists", to)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(a.Stdout, id)
	return nil
}

// reply answers a message: the recipient is its sender (or, for a message you
// sent, its recipient), and the reply joins the same thread.
func (a *App) reply(args []string) error {
	rest, subject, err := parseSubject(args)
	if err != nil {
		return err
	}
	if len(rest) < 1 {
		return usageError("reply <id> [-s subject]  (body on stdin)")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	id, err := a.resolve(rest[0])
	if err != nil {
		return err
	}
	m, err := s.Message(id)
	if err != nil {
		return err
	}
	me := a.me().Name
	if m == nil || (m.To != me && m.From != me) {
		return fmt.Errorf("no such message: %s", rest[0])
	}
	to := m.From
	if to == me {
		to = m.To
	}
	if subject == "" && m.Subject != "" {
		subject = m.Subject
		if !strings.HasPrefix(strings.ToLower(subject), "re:") {
			subject = "Re: " + subject
		}
	}
	if m.To == me { // answering a message is reading it
		if err := s.MarkRead(id, me, a.session(), a.now()); err != nil {
			return err
		}
	}
	return a.deliver(to, subject, id)
}

func (a *App) archive(args []string) error {
	if len(args) < 1 {
		return usageError("archive <id>...")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	me := a.me().Name
	for _, arg := range args {
		id, err := a.resolve(arg)
		if err != nil {
			return err
		}
		if err := s.Archive(id, me, a.session(), a.now()); err != nil {
			if errors.Is(err, store.ErrNotYours) {
				return fmt.Errorf("not your message: %s", arg)
			}
			return err
		}
	}
	return nil
}

func (a *App) thread(args []string) error {
	if len(args) != 1 {
		return usageError("thread <id>")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	id, err := a.resolve(args[0])
	if err != nil {
		return err
	}
	ms, err := s.Thread(id, a.me().Name)
	if err != nil {
		if errors.Is(err, store.ErrNotYours) {
			return fmt.Errorf("not your message: %s", args[0])
		}
		return err
	}
	for i, m := range ms {
		if i > 0 {
			fmt.Fprintln(a.Stdout)
		}
		a.printMsg(m)
	}
	return nil
}

func (a *App) search(args []string) error {
	if len(args) == 0 {
		return usageError("search <text>")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	hits, err := s.Search(a.me().Name, strings.Join(args, " "), 50)
	if err != nil {
		return err
	}
	for _, h := range hits {
		state := "unread"
		if h.ArchivedAt > 0 {
			state = "archived"
		}
		snip := strings.Join(strings.Fields(h.Snippet), " ")
		fmt.Fprintf(a.Stdout, "%-5d %s -> %s  %s  %-8s  %s\n", h.ID, h.From, h.To,
			time.Unix(h.CreatedAt, 0).UTC().Format("2006-01-02"), state, clip(snip, 120))
	}
	return nil
}

func (a *App) rel(path string) (string, bool) {
	w := a.me()
	if !w.InGit {
		return "", false
	}
	return identity.RelPath(w.Top, a.Cwd, path)
}

func (a *App) touchCmd(args []string) error {
	if len(args) < 1 {
		return usageError("touch <path>")
	}
	rel, ok := a.rel(args[0])
	if !ok {
		return nil
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	return s.Touch(a.me().Name, a.me().RepoKey, rel, a.now(), a.session())
}

// touchedCmd prints "name<TAB>epoch<TAB>status" for each other agent who
// edited the file within the collision window, most recent first.
func (a *App) touchedCmd(args []string) error {
	if len(args) < 1 {
		return usageError("touched <path>")
	}
	rel, ok := a.rel(args[0])
	if !ok {
		return nil
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	hits, err := s.Touched(a.me().Name, a.me().RepoKey, rel, a.now()-store.CollideAge)
	if err != nil {
		return err
	}
	for _, h := range hits {
		fmt.Fprintf(a.Stdout, "%s\t%d\t%s\n", h.Peer, h.At, h.Status)
	}
	return nil
}

// claimPath resolves a claim target; a directory gets a trailing slash so it
// covers everything below it.
func (a *App) claimPath(arg string) (string, error) {
	if !a.me().InGit {
		return "", errors.New("claims are per repo; run this inside a git worktree")
	}
	rel, ok := a.rel(arg)
	if !ok {
		return "", fmt.Errorf("%s is not inside this worktree", arg)
	}
	p := arg
	if !filepath.IsAbs(p) {
		p = filepath.Join(a.Cwd, p)
	}
	// A trailing slash is a directory claim even when the directory does not
	// exist yet: claiming newdir/ before creating it is the common case.
	if fi, err := os.Stat(p); (err == nil && fi.IsDir()) || strings.HasSuffix(arg, "/") {
		rel += "/"
	}
	return rel, nil
}

func (a *App) claim(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return usageError("claim <path> [hours]")
	}
	hours := 4.0
	if len(args) == 2 {
		h, err := strconv.ParseFloat(args[1], 64)
		if err != nil || h <= 0 || h > 24*7 {
			return fmt.Errorf("hours must be a number between 0 and 168, got %q", args[1])
		}
		hours = h
	}
	rel, err := a.claimPath(args[0])
	if err != nil {
		return err
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	now := a.now()
	expires := now + int64(hours*3600)
	err = s.AddClaim(w.Name, w.RepoKey, rel, expires, now)
	var ec *store.ErrClaimed
	if errors.As(err, &ec) {
		return fmt.Errorf("%s is claimed by %s (%s) until %s; ask them first: echo 'what you need' | pigeonhole send %s",
			rel, ec.Claim.Agent, ec.Claim.RelPath, clock(ec.Claim.ExpiresAt), ec.Claim.Agent)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "claimed %s until %s\n", rel, clock(expires))
	return nil
}

func (a *App) unclaim(args []string) error {
	if len(args) != 1 {
		return usageError("unclaim <path> | --all")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	rel := ""
	if args[0] != "--all" {
		if rel, err = a.claimPath(args[0]); err != nil {
			return err
		}
	}
	n, err := s.ReleaseClaim(w.Name, w.RepoKey, rel, a.now())
	if err != nil {
		return err
	}
	if n == 0 && rel != "" {
		return fmt.Errorf("you hold no claim on %s", rel)
	}
	fmt.Fprintf(a.Stdout, "released %d claim(s)\n", n)
	return nil
}

func (a *App) claims() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	cs, err := s.ActiveClaims(a.now())
	if err != nil {
		return err
	}
	now := a.now()
	for _, c := range cs {
		fmt.Fprintf(a.Stdout, "%-28s %-40s %-16s until %s (%s left)\n", c.Agent, c.RelPath, "("+repoName(c.RepoKey)+")", clock(c.ExpiresAt), hms(c.ExpiresAt-now))
	}
	return nil
}

func clock(t int64) string { return time.Unix(t, 0).Format("15:04") }

func (a *App) logCmd(args []string) error {
	if len(args) < 1 {
		return usageError("log <event> [arg]")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	arg := ""
	if len(args) > 1 {
		arg = strings.Join(args[1:], " ")
	}
	return s.Log(identity.Sanitize(args[0]), a.me().Name, a.session(), 0, arg, a.now())
}

func (a *App) sweep() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	return s.Sweep(a.me().Name, a.now())
}
