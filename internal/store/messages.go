package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Message is one note. Body is untrusted peer input.
type Message struct {
	ID         int64
	From       string
	To         string
	ThreadID   int64
	ReplyTo    int64
	Subject    string
	Body       string
	CreatedAt  int64
	NoticedAt  int64
	NoticedVia string
	ReadAt     int64
	ArchivedAt int64
	LegacyName string
}

const msgCols = `id, from_agent, to_agent, thread_id, reply_to, subject, body, created_at, noticed_at, noticed_via, read_at, archived_at, legacy_name`

func scanMsg(sc interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var thread, reply, noticed, read, archived sql.NullInt64
	var via, legacy sql.NullString
	err := sc.Scan(&m.ID, &m.From, &m.To, &thread, &reply, &m.Subject, &m.Body, &m.CreatedAt, &noticed, &via, &read, &archived, &legacy)
	m.ThreadID, m.ReplyTo, m.NoticedAt, m.ReadAt, m.ArchivedAt = nullInt(thread), nullInt(reply), nullInt(noticed), nullInt(read), nullInt(archived)
	m.NoticedVia, m.LegacyName = via.String, legacy.String
	if m.ThreadID == 0 {
		m.ThreadID = m.ID
	}
	return m, err
}

func (s *Store) queryMsgs(q string, args ...any) ([]Message, error) {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ErrNoMailbox is returned when sending to a name with no live mailbox.
var ErrNoMailbox = errors.New("no such mailbox")

// Send delivers a message and returns its id. The recipient must have a
// mailbox that is not retired; send does not create mailboxes, so a typo
// fails loudly instead of filling a box nobody reads. replyTo > 0 files the
// message in that message's thread.
func (s *Store) Send(from, to, subject, body string, replyTo, now int64, session string) (int64, error) {
	if len(body) > MaxBody {
		return 0, fmt.Errorf("message body is %d bytes; the limit is %d", len(body), MaxBody)
	}
	subject = SanitizeSubject(subject)
	var id int64
	err := s.Tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM agents WHERE name = ? AND retired_at IS NULL`, to).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNoMailbox
		}
		var thread sql.NullInt64
		var reply sql.NullInt64
		if replyTo > 0 {
			var t sql.NullInt64
			if err := tx.QueryRow(`SELECT COALESCE(thread_id, id) FROM messages WHERE id = ?`, replyTo).Scan(&t); err != nil {
				return fmt.Errorf("no message %d to reply to", replyTo)
			}
			thread, reply = t, sql.NullInt64{Int64: replyTo, Valid: true}
		}
		res, err := tx.Exec(`INSERT INTO messages (from_agent, to_agent, thread_id, reply_to, subject, body, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, from, to, thread, reply, subject, body, now)
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		if !thread.Valid {
			if _, err := tx.Exec(`UPDATE messages SET thread_id = id WHERE id = ?`, id); err != nil {
				return err
			}
		}
		return logTx(tx, now, "send", from, session, id, to+"/"+fmt.Sprint(id))
	})
	return id, err
}

// Unread lists a mailbox's unarchived mail, oldest first.
func (s *Store) Unread(name string) ([]Message, error) {
	return s.queryMsgs(`SELECT `+msgCols+` FROM messages WHERE to_agent = ? AND archived_at IS NULL ORDER BY id`, name)
}

// Message returns one message by id, or nil.
func (s *Store) Message(id int64) (*Message, error) {
	ms, err := s.queryMsgs(`SELECT `+msgCols+` FROM messages WHERE id = ?`, id)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	return &ms[0], nil
}

// ByLegacyName finds a migrated message by its old filename in one mailbox,
// so a path an agent saw before the upgrade still resolves.
func (s *Store) ByLegacyName(to, name string) (int64, error) {
	var id int64
	err := s.DB.QueryRow(`SELECT id FROM messages WHERE to_agent = ? AND legacy_name = ?`, to, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// MarkRead records the first time the recipient opened a message.
func (s *Store) MarkRead(id int64, me, session string, now int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE messages SET read_at = ?, read_session = ? WHERE id = ? AND to_agent = ? AND read_at IS NULL`,
			now, session, id, me)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return logTx(tx, now, "read", me, session, id, "")
		}
		return nil
	})
}

// ErrNotYours is returned when an agent acts on a message addressed to
// someone else. Confinement is what stops archive being used to take a
// peer's unread message out of their inbox.
var ErrNotYours = errors.New("not your message")

// Archive files one of the caller's own unread messages as acted on.
func (s *Store) Archive(id int64, me, session string, now int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		var to string
		var archived, read sql.NullInt64
		err := tx.QueryRow(`SELECT to_agent, archived_at, read_at FROM messages WHERE id = ?`, id).Scan(&to, &archived, &read)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no such message: %d", id)
		}
		if err != nil {
			return err
		}
		if to != me {
			return ErrNotYours
		}
		if archived.Valid {
			return fmt.Errorf("message %d is already archived", id)
		}
		if _, err := tx.Exec(`UPDATE messages SET archived_at = ?, archived_session = ?,
			read_at = COALESCE(read_at, ?), read_session = COALESCE(read_session, ?) WHERE id = ?`,
			now, session, now, session, id); err != nil {
			return err
		}
		if !read.Valid { // archived unopened: that is its first read too
			if err := logTx(tx, now, "read", me, session, id, ""); err != nil {
				return err
			}
		}
		return logTx(tx, now, "archive", me, session, id, fmt.Sprint(id))
	})
}

// Thread returns every message in a thread that the caller sent or received,
// oldest first. Other agents' side conversations stay private.
func (s *Store) Thread(id int64, me string) ([]Message, error) {
	var thread int64
	err := s.DB.QueryRow(`SELECT COALESCE(thread_id, id) FROM messages WHERE id = ? AND (to_agent = ? OR from_agent = ?)`, id, me, me).Scan(&thread)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotYours
	}
	if err != nil {
		return nil, err
	}
	return s.queryMsgs(`SELECT `+msgCols+` FROM messages WHERE COALESCE(thread_id, id) = ? AND (to_agent = ? OR from_agent = ?) ORDER BY id`, thread, me, me)
}

// SearchHit is a message that matched, with a short excerpt.
type SearchHit struct {
	Message
	Snippet string
}

// Search finds the caller's own mail, sent or received, archived or not.
// With FTS5 every word must match (prefix match on the last one); without it
// the whole text is matched as a substring.
func (s *Store) Search(me, text string, limit int) ([]SearchHit, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("empty search")
	}
	var rows *sql.Rows
	var err error
	if s.FTS {
		rows, err = s.DB.Query(`SELECT `+prefixed("m.", msgCols)+`, snippet(messages_fts, 1, '[', ']', '...', 12)
			FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid
			WHERE messages_fts MATCH ? AND (m.to_agent = ? OR m.from_agent = ?)
			ORDER BY m.id DESC LIMIT ?`, ftsQuery(text), me, me, limit)
	} else {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text) + "%"
		rows, err = s.DB.Query(`SELECT `+msgCols+`, substr(body, 1, 80) FROM messages
			WHERE (body LIKE ? ESCAPE '\' OR subject LIKE ? ESCAPE '\') AND (to_agent = ? OR from_agent = ?)
			ORDER BY id DESC LIMIT ?`, like, like, me, me, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SearchHit
	for rows.Next() {
		var h SearchHit
		var thread, reply, noticed, read, archived sql.NullInt64
		var via, legacy sql.NullString
		if err := rows.Scan(&h.ID, &h.From, &h.To, &thread, &reply, &h.Subject, &h.Body, &h.CreatedAt, &noticed, &via, &read, &archived, &legacy, &h.Snippet); err != nil {
			return nil, err
		}
		h.ThreadID, h.ReplyTo, h.ReadAt, h.ArchivedAt = nullInt(thread), nullInt(reply), nullInt(read), nullInt(archived)
		if h.ThreadID == 0 {
			h.ThreadID = h.ID
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func prefixed(p, cols string) string {
	parts := strings.Split(cols, ", ")
	for i := range parts {
		parts[i] = p + parts[i]
	}
	return strings.Join(parts, ", ")
}

// ftsQuery turns free text into an FTS5 query that cannot be a syntax error:
// every word is quoted, and the last one is a prefix match.
func ftsQuery(text string) string {
	words := strings.Fields(text)
	for i, w := range words {
		words[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
	}
	if n := len(words); n > 0 {
		words[n-1] += "*"
	}
	return strings.Join(words, " ")
}

// Notice is what a hook may say about new mail: counts and names only.
type Notice struct {
	Unread  int
	Senders []string // distinct, sorted, at most five
	MaxID   int64
}

// PendingNotice reports whether a mailbox holds an unread message above the
// given high-water mark. It is a single read, so the common case on the hot
// path, nothing new, never takes the write lock.
func (s *Store) PendingNotice(name string, mark func(*Agent) int64) (*Agent, int64, error) {
	a, err := s.Agent(name)
	if err != nil || a == nil {
		return nil, 0, err
	}
	var max sql.NullInt64
	if err := s.DB.QueryRow(`SELECT max(id) FROM messages WHERE to_agent = ? AND archived_at IS NULL`, name).Scan(&max); err != nil {
		return nil, 0, err
	}
	if !max.Valid || max.Int64 <= mark(a) {
		return a, 0, nil
	}
	return a, max.Int64, nil
}

// ClaimNotice advances notified_id (or stop_id when stop is true) to maxID
// and reports whether this caller won the right to announce. The UPDATE's
// condition makes it atomic: of two hooks racing on one arrival exactly one
// sees a row change. Messages covered for the first time are stamped with
// the channel that announced them, for the delivery funnel.
func (s *Store) ClaimNotice(name string, maxID int64, stop bool, channel, session string, now int64) (*Notice, error) {
	col := "notified_id"
	if stop {
		col = "stop_id"
	}
	var n *Notice
	err := s.Tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE agents SET `+col+` = ? WHERE name = ? AND `+col+` < ?`, maxID, name, maxID)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k == 0 {
			return nil
		}
		if _, err := tx.Exec(`UPDATE messages SET noticed_at = ?, noticed_via = ?, noticed_session = ?
			WHERE to_agent = ? AND archived_at IS NULL AND noticed_at IS NULL AND id <= ?`,
			now, channel, session, name, maxID); err != nil {
			return err
		}
		n, err = noticeTx(tx, name)
		if err != nil {
			return err
		}
		ev := "notify"
		if stop {
			ev = "block"
		}
		return logTx(tx, now, ev, name, session, 0, channel)
	})
	return n, err
}

func noticeTx(tx *sql.Tx, name string) (*Notice, error) {
	n := &Notice{}
	if err := tx.QueryRow(`SELECT count(*), COALESCE(max(id), 0) FROM messages WHERE to_agent = ? AND archived_at IS NULL`, name).Scan(&n.Unread, &n.MaxID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT DISTINCT from_agent FROM messages WHERE to_agent = ? AND archived_at IS NULL ORDER BY from_agent LIMIT 5`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		n.Senders = append(n.Senders, f)
	}
	return n, rows.Err()
}

// MarkAnnounced is session-start's half of once-per-arrival: whatever it
// reported is not announced again on the first prompt. The mark never moves
// backwards. Unread messages not yet stamped are credited to session-start.
func (s *Store) MarkAnnounced(name string, session string, now int64) (*Notice, error) {
	var n *Notice
	err := s.Tx(func(tx *sql.Tx) error {
		var err error
		n, err = noticeTx(tx, name)
		if err != nil || n.Unread == 0 {
			return err
		}
		if _, err := tx.Exec(`UPDATE agents SET notified_id = max(notified_id, ?) WHERE name = ?`, n.MaxID, name); err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE messages SET noticed_at = ?, noticed_via = 'session-start', noticed_session = ?
			WHERE to_agent = ? AND archived_at IS NULL AND noticed_at IS NULL`, now, session, name)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k > 0 {
			return logTx(tx, now, "notify", name, session, 0, "session-start")
		}
		return nil
	})
	return n, err
}
