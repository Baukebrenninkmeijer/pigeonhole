package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
)

// Queued is a send the hub has not taken yet.
type Queued struct {
	ID        int64
	Sender    string
	Kind      string
	Recipient string
	Room      string
	ParentID  int64
	Text      string
	ClientID  string
	CreatedAt int64
	Attempts  int
}

// NewClientID is a random id for one outgoing message, unique enough that
// the hub can recognise a resend of it.
func NewClientID() string {
	var b [12]byte
	rand.Read(b[:])
	return "ph-" + hex.EncodeToString(b[:])
}

// Enqueue stores a send for later. It returns the outbox row id.
func (s *Store) Enqueue(q Queued, now int64) (int64, error) {
	if q.ClientID == "" {
		q.ClientID = NewClientID()
	}
	res, err := s.DB.Exec(`INSERT INTO outbox (sender, kind, recipient, room, parent_id, text, client_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, q.Sender, q.Kind, q.Recipient, q.Room, q.ParentID, q.Text, q.ClientID, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// HasQueued is the cheap test the hooks make before they flush.
func (s *Store) HasQueued() bool {
	var one int
	return s.DB.QueryRow(`SELECT 1 FROM outbox WHERE sent_id IS NULL AND failed_at IS NULL LIMIT 1`).Scan(&one) == nil
}

// OutboxCounts reports queued, sent and failed rows still on record.
func (s *Store) OutboxCounts() (queued, sent, failed int, err error) {
	err = s.DB.QueryRow(`SELECT COALESCE(sum(sent_id IS NULL AND failed_at IS NULL), 0),
		COALESCE(sum(sent_id IS NOT NULL), 0), COALESCE(sum(failed_at IS NOT NULL), 0) FROM outbox`).Scan(&queued, &sent, &failed)
	return
}

// Failed lists outbox rows the hub refused, newest first, without their text.
func (s *Store) Failed(limit int) ([]Queued, []string, error) {
	rows, err := s.DB.Query(`SELECT id, kind, recipient, created_at, last_error FROM outbox
		WHERE failed_at IS NOT NULL ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var qs []Queued
	var errs []string
	for rows.Next() {
		var q Queued
		var e string
		if err := rows.Scan(&q.ID, &q.Kind, &q.Recipient, &q.CreatedAt, &e); err != nil {
			return nil, nil, err
		}
		qs, errs = append(qs, q), append(errs, e)
	}
	return qs, errs, rows.Err()
}

// NextQueued returns the oldest queued row, or nil when the outbox is empty.
func (s *Store) NextQueued() (*Queued, error) {
	var q Queued
	err := s.DB.QueryRow(`SELECT id, sender, kind, recipient, room, parent_id, text, client_id, created_at, attempts
		FROM outbox WHERE sent_id IS NULL AND failed_at IS NULL ORDER BY id LIMIT 1`).Scan(
		&q.ID, &q.Sender, &q.Kind, &q.Recipient, &q.Room, &q.ParentID, &q.Text, &q.ClientID, &q.CreatedAt, &q.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &q, nil
}

// MarkSent records the hub's id for a row, in one transaction, only if no one
// recorded one first. It reports whether this call did.
func (s *Store) MarkSent(id, serverID, now int64) (bool, error) {
	ok := false
	err := s.Tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE outbox SET sent_id = ?, sent_at = ?, attempts = attempts + 1, last_error = ''
			WHERE id = ? AND sent_id IS NULL`, serverID, now, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		ok = n == 1
		return nil
	})
	return ok, err
}

// MarkAttempt records a try that did not reach the hub; the row stays queued.
func (s *Store) MarkAttempt(id int64, why string) error {
	_, err := s.DB.Exec(`UPDATE outbox SET attempts = attempts + 1, last_error = ? WHERE id = ?`, flatten(why), id)
	return err
}

// MarkFailed takes a row the hub refused out of the queue, so one bad
// message cannot hold up the ones behind it. It stays on record for `hub
// status` until it ages out.
func (s *Store) MarkFailed(id int64, why string, now int64) error {
	_, err := s.DB.Exec(`UPDATE outbox SET attempts = attempts + 1, last_error = ?, failed_at = ? WHERE id = ? AND sent_id IS NULL`,
		flatten(why), now, id)
	return err
}

// TakeLease takes or renews a named lease until now+ttl and reports whether
// owner holds it. An expired lease (its holder died) can be taken over.
func (s *Store) TakeLease(name, owner string, now, ttl int64) (bool, error) {
	res, err := s.DB.Exec(`INSERT INTO leases (name, owner, expires_at) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET owner = excluded.owner, expires_at = excluded.expires_at
		WHERE leases.owner = excluded.owner OR leases.expires_at < ?`, name, owner, now+ttl, now)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ReleaseLease drops a lease if owner still holds it.
func (s *Store) ReleaseLease(name, owner string) error {
	_, err := s.DB.Exec(`DELETE FROM leases WHERE name = ? AND owner = ?`, name, owner)
	return err
}
