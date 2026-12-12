package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

// Mail lives in the hub. Every command here is a REST call made as this
// worktree's name; the only local mail state is the outbox of sends the hub
// has not taken yet.

const (
	cmdTimeout   = 10 * time.Second // one request from a command someone runs
	hookTimeout  = time.Second      // one request from a hook
	flushBudget  = 30 * time.Second // a command's whole outbox flush
	leaseTTL     = 60               // seconds; renewed before every send
	unreadLimit  = 100              // unread mail fetched by check, inbox and read
	historyLimit = 100              // what search, thread and read <id> look through (the hub's cap)
)

// errLeaseBusy means another process is flushing the outbox right now.
var errLeaseBusy = errors.New("another pigeonhole process is sending the outbox")

func (a *App) hubConfig() hub.Config {
	if a.hubCfg == nil {
		c := hub.Load(a.Home, a.Getenv)
		a.hubCfg = &c
	}
	return *a.hubCfg
}

func (a *App) hubClient() (*hub.Client, error) { return hub.New(a.hubConfig()) }

// as is the name this worktree uses on the hub.
func (a *App) as() string { return hub.Name(a.me().Name) }

// call runs one hub request with a command's timeout and, when it worked,
// sends whatever is waiting in the outbox: the hub is evidently back.
func (a *App) call(fn func(context.Context, *hub.Client) error) error {
	c, err := a.hubClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	if err := fn(ctx, c); err != nil {
		return err
	}
	a.flushQuietly(c, flushBudget)
	return nil
}

// flushQuietly flushes after a successful call and says on stderr what it
// delivered, never failing the command that triggered it.
func (a *App) flushQuietly(c *hub.Client, budget time.Duration) {
	s, err := a.db()
	if err != nil || !s.HasQueued() {
		return
	}
	if n, _ := a.flush(c, s, budget); n > 0 {
		fmt.Fprintf(a.Stderr, "pigeonhole: delivered %d queued message(s)\n", n)
	}
}

// flush sends queued messages oldest first, each exactly once. One process
// at a time holds the outbox lease, so the order is the order they were
// queued in. A message is marked sent in a transaction that records the
// hub's id, and only if no one marked it first; the client_id it carries
// lets the hub recognise a resend after a timeout that hid a success. It
// stops at the first sign that the hub is gone or the token is bad, and
// moves on past a message the hub refused, which is kept for `hub status`.
func (a *App) flush(c *hub.Client, s *store.Store, budget time.Duration) (int, error) {
	owner := fmt.Sprintf("%d-%s", os.Getpid(), store.NewClientID())
	ok, err := s.TakeLease("outbox", owner, a.now(), leaseTTL)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, errLeaseBusy
	}
	defer s.ReleaseLease("outbox", owner)
	deadline := time.Now().Add(budget)
	sent := 0
	for time.Now().Before(deadline) {
		q, err := s.NextQueued()
		if err != nil || q == nil {
			return sent, err
		}
		if ok, err := s.TakeLease("outbox", owner, a.now(), leaseTTL); err != nil || !ok {
			return sent, errLeaseBusy // lost it: someone else carries on
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		ctx, cancel2 := context.WithTimeout(ctx, cmdTimeout)
		id, err := c.Send(ctx, hub.Outgoing{Kind: q.Kind, To: q.Recipient, Room: q.Room, ParentID: q.ParentID,
			Text: q.Text, As: q.Sender, ClientID: q.ClientID})
		cancel2()
		cancel()
		var ae *hub.APIError
		switch {
		case err == nil:
			if _, err := s.MarkSent(q.ID, id, a.now()); err != nil {
				return sent, err
			}
			sent++
		case hub.IsUnreachable(err):
			a.debug(s.MarkAttempt(q.ID, err.Error()))
			return sent, err
		case errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403):
			a.debug(s.MarkAttempt(q.ID, err.Error()))
			return sent, err // not this message's fault: keep it queued
		default:
			a.debug(s.MarkFailed(q.ID, err.Error(), a.now()))
		}
	}
	return sent, nil
}

// post sends one message. It always goes through the outbox, which makes
// the outbox the write-ahead log: queued messages leave before this one, the
// order holds, and a crash between the request and the bookkeeping cannot
// lose it. When the hub is unreachable the message stays queued and the
// command still succeeds.
func (a *App) post(o hub.Outgoing) error {
	c, err := a.hubClient()
	if err != nil {
		return err
	}
	if strings.TrimSpace(o.Text) == "" {
		return errors.New("the message is empty; pass the text on stdin")
	}
	if len(o.Text) > hub.MaxText {
		return fmt.Errorf("the message is %d bytes; the hub takes at most %d", len(o.Text), hub.MaxText)
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	me := a.as()
	rowID, err := s.Enqueue(store.Queued{Sender: me, Kind: o.Kind, Recipient: o.To, Room: o.Room, ParentID: o.ParentID, Text: o.Text}, a.now())
	if err != nil {
		return err
	}
	// Another process may hold the lease; it sends everything queued,
	// including this row, so wait a little for it rather than reorder.
	var ferr error
	for wait := time.Now().Add(3 * time.Second); ; {
		_, ferr = a.flush(c, s, flushBudget)
		if !errors.Is(ferr, errLeaseBusy) || !time.Now().Before(wait) {
			break
		}
		time.Sleep(50 * time.Millisecond)
		if st, _, _ := a.outboxRow(s, rowID); st != "queued" {
			break
		}
	}
	state, sentID, why := a.outboxRow(s, rowID)
	switch state {
	case "sent":
		a.logSend(s, o)
		fmt.Fprintln(a.Stdout, sentID)
		return nil
	case "failed":
		s.DB.Exec(`DELETE FROM outbox WHERE id = ?`, rowID) // the caller sees the refusal now
		return errors.New(why)
	}
	var ae *hub.APIError
	if errors.As(ferr, &ae) { // a bad token: nothing will deliver this until it is fixed
		s.DB.Exec(`DELETE FROM outbox WHERE id = ? AND sent_id IS NULL`, rowID)
		return ferr
	}
	a.logSend(s, o)
	if errors.Is(ferr, errLeaseBusy) {
		fmt.Fprintln(a.Stdout, "queued (another process is sending the outbox)")
	} else {
		fmt.Fprintln(a.Stdout, "queued (hub unreachable)")
	}
	return nil
}

// outboxRow reports a row's state: "sent" with the hub's id, "failed" with
// the hub's reason, or "queued".
func (a *App) outboxRow(s *store.Store, id int64) (state string, sentID int64, why string) {
	var sent, failed *int64
	s.DB.QueryRow(`SELECT sent_id, failed_at, last_error FROM outbox WHERE id = ?`, id).Scan(&sent, &failed, &why)
	switch {
	case sent != nil:
		return "sent", *sent, ""
	case failed != nil:
		return "failed", 0, why
	}
	return "queued", 0, why
}

// logSend keeps the local half of the collision metric: a warning counts as
// answered when the warned agent wrote to that peer soon after.
func (a *App) logSend(s *store.Store, o hub.Outgoing) {
	to := o.To
	if to == "" {
		to = o.Room
	}
	a.debug(s.Log("send", a.me().Name, a.session(), 0, to+"/", a.now()))
}

// body reads the message text from stdin, with an optional subject line.
func (a *App) body(subject string) (string, error) {
	text, err := a.readStdin(hub.MaxText)
	if err != nil {
		return "", err
	}
	if subject = strings.TrimSpace(strings.ReplaceAll(subject, "\n", " ")); subject != "" {
		text = "subject: " + subject + "\n\n" + text
	}
	return text, nil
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

// send, ask and post differ only in kind: a note, a task, a room post.
func (a *App) send(kind string, args []string) error {
	rest, subject, err := parseSubject(args)
	if err != nil {
		return err
	}
	if kind == "post" {
		if len(rest) > 1 {
			return usageError("post [room]  (text on stdin; room defaults to all)")
		}
		room := "all"
		if len(rest) == 1 {
			room = hub.Name(rest[0])
		}
		text, err := a.body(subject)
		if err != nil {
			return err
		}
		return a.post(hub.Outgoing{Kind: "post", Room: room, Text: text})
	}
	if len(rest) != 1 {
		return usageError(kind + " <agent> [-s subject]  (text on stdin)")
	}
	text, err := a.body(subject)
	if err != nil {
		return err
	}
	if kind == "send" {
		kind = "direct"
	}
	return a.post(hub.Outgoing{Kind: kind, To: hub.Name(identity.Sanitize(rest[0])), Text: text})
}

// reply answers a message: the hub sends it to that message's sender in the
// same thread. Answering a message marks it read.
func (a *App) reply(args []string) error {
	rest, subject, err := parseSubject(args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usageError("reply <id> [-s subject]  (text on stdin)")
	}
	id, err := msgID(rest[0])
	if err != nil {
		return err
	}
	text, err := a.body(subject)
	if err != nil {
		return err
	}
	if err := a.post(hub.Outgoing{Kind: "reply", ParentID: id, Text: text}); err != nil {
		return err
	}
	if c, err := a.hubClient(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
		defer cancel()
		a.debug(c.MarkRead(ctx, a.as(), []int64{id}))
	}
	return nil
}

func msgID(arg string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(arg, "#"), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("not a message id: %s", arg)
	}
	return id, nil
}

func msgIDs(args []string) ([]int64, error) {
	var ids []int64
	for _, arg := range args {
		id, err := msgID(arg)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// fetch lists this worktree's inbox without marking anything read: reading
// and archiving are separate steps, as they always were.
func (a *App) fetch(unreadOnly bool, limit int) ([]hub.Message, error) {
	var in *hub.Inbox
	err := a.call(func(ctx context.Context, c *hub.Client) error {
		var err error
		in, err = c.Inbox(ctx, a.as(), unreadOnly, limit, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	ms := in.Messages
	sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
	return ms, nil
}

// check prints unread message ids, oldest first, one per line. Nothing
// printed means no mail.
func (a *App) check() error {
	ms, err := a.fetch(true, unreadLimit)
	if err != nil {
		return err
	}
	for _, m := range ms {
		fmt.Fprintln(a.Stdout, m.ID)
	}
	return nil
}

func (a *App) inbox() error {
	ms, err := a.fetch(true, unreadLimit)
	if err != nil {
		return err
	}
	now := a.now()
	for _, m := range ms {
		line := fmt.Sprintf("%-6d %-7s %-28s %6s ago", m.ID, m.Kind, m.From, ago(now-int64(m.CreatedAt)))
		if m.ThreadID != 0 && m.ThreadID != m.ID {
			line += fmt.Sprintf("  thread %d", m.ThreadID)
		}
		first, _, _ := strings.Cut(strings.TrimSpace(m.Text), "\n")
		fmt.Fprintln(a.Stdout, line+"  "+clip(strings.Join(strings.Fields(first), " "), 70))
	}
	return nil
}

func (a *App) printMsg(m hub.Message) {
	fmt.Fprintf(a.Stdout, "---\nid: %d\nkind: %s\nfrom: %s\n", m.ID, m.Kind, m.From)
	if m.Room != "" {
		fmt.Fprintf(a.Stdout, "room: %s\n", m.Room)
	}
	fmt.Fprintf(a.Stdout, "at: %s\nthread: %d\n", iso(int64(m.CreatedAt)), m.ThreadID)
	if m.ParentID > 0 {
		fmt.Fprintf(a.Stdout, "in-reply-to: %d\n", m.ParentID)
	}
	body := m.Text
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	fmt.Fprintf(a.Stdout, "---\n\n%s", body)
}

// read prints messages: all unread ones, or the given ids from this
// worktree's inbox. It does not mark them read; `archive` does, once you
// have acted on them.
func (a *App) read(args []string) error {
	ids, err := msgIDs(args)
	if err != nil {
		return err
	}
	var ms []hub.Message
	if len(ids) == 0 {
		if ms, err = a.fetch(true, unreadLimit); err != nil {
			return err
		}
	} else {
		all, err := a.fetch(false, historyLimit)
		if err != nil {
			return err
		}
		byID := map[int64]hub.Message{}
		for _, m := range all {
			byID[m.ID] = m
		}
		for _, id := range ids {
			m, ok := byID[id]
			if !ok {
				return fmt.Errorf("message %d is not in your inbox (of the last %d)", id, historyLimit)
			}
			ms = append(ms, m)
		}
	}
	for i, m := range ms {
		if i > 0 {
			fmt.Fprintln(a.Stdout)
		}
		a.printMsg(m)
	}
	return nil
}

// archive marks messages read on the hub: done with, out of the unread count.
func (a *App) archive(args []string) error {
	if len(args) < 1 {
		return usageError("archive <id>...")
	}
	ids, err := msgIDs(args)
	if err != nil {
		return err
	}
	return a.call(func(ctx context.Context, c *hub.Client) error { return c.MarkRead(ctx, a.as(), ids) })
}

// thread prints the messages of one conversation that reached this worktree,
// oldest first. The hub has no thread endpoint, so it looks through the last
// historyLimit messages of the inbox; replies you sent are not in it.
func (a *App) thread(args []string) error {
	if len(args) != 1 {
		return usageError("thread <id>")
	}
	id, err := msgID(args[0])
	if err != nil {
		return err
	}
	all, err := a.fetch(false, historyLimit)
	if err != nil {
		return err
	}
	tid := int64(0)
	for _, m := range all {
		if m.ID == id || m.ThreadID == id {
			tid = m.ThreadID
			if tid == 0 {
				tid = m.ID
			}
			break
		}
	}
	if tid == 0 {
		return fmt.Errorf("message %d is not in your inbox (of the last %d)", id, historyLimit)
	}
	n := 0
	for _, m := range all {
		if m.ThreadID == tid || m.ID == tid {
			if n > 0 {
				fmt.Fprintln(a.Stdout)
			}
			a.printMsg(m)
			n++
		}
	}
	return nil
}

// search finds received mail whose text or sender contains every word,
// ignoring case. The hub has no search endpoint, so this filters the last
// historyLimit messages of the inbox.
func (a *App) search(args []string) error {
	if len(args) == 0 {
		return usageError("search <text>")
	}
	words := strings.Fields(strings.ToLower(strings.Join(args, " ")))
	if len(words) == 0 {
		return usageError("search <text>")
	}
	all, err := a.fetch(false, historyLimit)
	if err != nil {
		return err
	}
	for i := len(all) - 1; i >= 0; i-- {
		m := all[i]
		hay := strings.ToLower(m.From + " " + m.Text)
		hit := true
		for _, w := range words {
			if !strings.Contains(hay, w) {
				hit = false
				break
			}
		}
		if !hit {
			continue
		}
		snip := strings.Join(strings.Fields(m.Text), " ")
		fmt.Fprintf(a.Stdout, "%-6d %-28s %s  %s\n", m.ID, m.From, time.Unix(int64(m.CreatedAt), 0).UTC().Format("2006-01-02"), clip(snip, 120))
	}
	return nil
}
