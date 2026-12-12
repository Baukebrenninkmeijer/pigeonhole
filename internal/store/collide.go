package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Touch records that an agent edited a file. Paths are relative to the
// worktree root and keyed by repo identity, so the same file in two
// worktrees of one repo compares equal and two repos sharing a path never do.
func (s *Store) Touch(agent, repoKey, rel string, now int64, session string) error {
	return s.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO touched (agent, repo_key, relpath, at) VALUES (?, ?, ?, ?)`, agent, repoKey, rel, now); err != nil {
			return err
		}
		return logTx(tx, now, "edit", agent, session, 0, rel)
	})
}

// Toucher is a peer who edited a file recently.
type Toucher struct {
	Peer   string
	At     int64
	Status string
}

// Touched lists other agents who edited the file since `since`, the most
// recent edit per agent.
func (s *Store) Touched(me, repoKey, rel string, since int64) ([]Toucher, error) {
	rows, err := s.DB.Query(`SELECT t.agent, max(t.at), COALESCE(a.status, '')
		FROM touched t LEFT JOIN agents a ON a.name = t.agent
		WHERE t.repo_key = ? AND t.relpath = ? AND t.at >= ? AND t.agent != ?
		GROUP BY t.agent ORDER BY max(t.at) DESC, t.agent`, repoKey, rel, since, me)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Toucher
	for rows.Next() {
		var t Toucher
		if err := rows.Scan(&t.Peer, &t.At, &t.Status); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MarkWarned records that `me` was warned about a peer's edit or claim and
// reports whether this is the first time. The primary key makes it atomic,
// so two hooks racing on one edit warn once.
func (s *Store) MarkWarned(me, peer, kind, repoKey, rel string, at int64) (bool, error) {
	res, err := s.DB.Exec(`INSERT OR IGNORE INTO warned (agent, peer, kind, repo_key, relpath, at) VALUES (?, ?, ?, ?, ?, ?)`,
		me, peer, kind, repoKey, rel, at)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Claim is an advisory hold on a file or, with a trailing slash, a directory.
type Claim struct {
	RepoKey   string
	RelPath   string
	Agent     string
	CreatedAt int64
	ExpiresAt int64
}

// Covers reports whether the claim covers a repo-relative path.
func (c Claim) Covers(rel string) bool {
	if strings.HasSuffix(c.RelPath, "/") {
		return strings.HasPrefix(rel, c.RelPath)
	}
	return c.RelPath == rel
}

// ErrClaimed is returned when someone else holds a live claim.
type ErrClaimed struct{ Claim Claim }

func (e *ErrClaimed) Error() string {
	return "claimed by " + e.Claim.Agent
}

// AddClaim claims a path until expires. Re-claiming your own path extends it;
// a live claim by someone else on the same path, a directory above it, or a
// path below it is refused.
func (s *Store) AddClaim(agent, repoKey, rel string, expires, now int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		live, err := claimsTx(tx, `WHERE repo_key = ? AND expires_at > ? AND agent != ?`, repoKey, now, agent)
		if err != nil {
			return err
		}
		probe := Claim{RelPath: rel}
		for _, c := range live {
			if c.Covers(rel) || probe.Covers(c.RelPath) {
				return &ErrClaimed{Claim: c}
			}
		}
		if _, err := tx.Exec(`INSERT INTO claims (repo_key, relpath, agent, created_at, expires_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(repo_key, relpath) DO UPDATE SET agent = excluded.agent, created_at = excluded.created_at, expires_at = excluded.expires_at`,
			repoKey, rel, agent, now, expires); err != nil {
			return err
		}
		return logTx(tx, now, "claim", agent, "", 0, rel)
	})
}

// ReleaseClaim drops the caller's live claims. With rel empty it drops all of
// them. A released claim expires now rather than vanishing, so stats can
// still count it. It returns how many were released.
func (s *Store) ReleaseClaim(agent, repoKey, rel string, now int64) (int, error) {
	n := 0
	err := s.Tx(func(tx *sql.Tx) error {
		q := `UPDATE claims SET expires_at = ? WHERE agent = ? AND expires_at > ?`
		args := []any{now, agent, now}
		if rel != "" {
			q += ` AND repo_key = ? AND relpath = ?`
			args = append(args, repoKey, rel)
		}
		res, err := tx.Exec(q, args...)
		if err != nil {
			return err
		}
		k, _ := res.RowsAffected()
		n = int(k)
		if n > 0 {
			return logTx(tx, now, "unclaim", agent, "", 0, rel)
		}
		return nil
	})
	return n, err
}

// ActiveClaims lists live claims, soonest expiry first.
func (s *Store) ActiveClaims(now int64) ([]Claim, error) {
	return claimsTx(s.DB, `WHERE expires_at > ? ORDER BY expires_at, relpath`, now)
}

// ClaimsAgainst lists live claims held by others in one repo that cover rel.
func (s *Store) ClaimsAgainst(me, repoKey, rel string, now int64) ([]Claim, error) {
	live, err := claimsTx(s.DB, `WHERE repo_key = ? AND expires_at > ? AND agent != ? ORDER BY relpath`, repoKey, now, me)
	if err != nil {
		return nil, err
	}
	var out []Claim
	for _, c := range live {
		if c.Covers(rel) {
			out = append(out, c)
		}
	}
	return out, nil
}

type querier interface {
	Query(string, ...any) (*sql.Rows, error)
}

func claimsTx(q querier, where string, args ...any) ([]Claim, error) {
	rows, err := q.Query(`SELECT repo_key, relpath, agent, created_at, expires_at FROM claims `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Claim
	for rows.Next() {
		var c Claim
		if err := rows.Scan(&c.RepoKey, &c.RelPath, &c.Agent, &c.CreatedAt, &c.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Log appends an event. Metrics come only from this table and the rest of
// the database, so anything worth measuring is logged where it happens.
func (s *Store) Log(event, agent, session string, msgID int64, arg string, now int64) error {
	_, err := s.DB.Exec(`INSERT INTO events (at, event, agent, session, msg_id, arg) VALUES (?, ?, ?, ?, ?, ?)`,
		now, event, agent, session, nullID(msgID), flatten(arg))
	return err
}

func logTx(tx *sql.Tx, now int64, event, agent, session string, msgID int64, arg string) error {
	_, err := tx.Exec(`INSERT INTO events (at, event, agent, session, msg_id, arg) VALUES (?, ?, ?, ?, ?, ?)`,
		now, event, agent, session, nullID(msgID), flatten(arg))
	return err
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func flatten(s string) string {
	if len(s) > 300 {
		s = s[:300]
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r == '\r' {
			return ' '
		}
		return r
	}, s)
}

// HookBuckets are the upper bounds, in milliseconds, of the hook duration
// histogram. The last bucket is open-ended.
var HookBuckets = []int64{1, 2, 5, 10, 20, 50, 100, 250, 500, 1000}

// RecordHook counts one hook invocation in the duration histogram. It is
// best effort and bounded by HookBusy: the number is only worth having if
// taking it can never be what makes a hook slow, so a locked database means
// this sample is dropped.
func (s *Store) RecordHook(hook string, ms float64, now int64) error {
	ctx, cancel := context.WithTimeout(context.Background(), HookBusy*time.Millisecond)
	defer cancel()
	b := len(HookBuckets)
	for i, ub := range HookBuckets {
		if ms <= float64(ub) {
			b = i
			break
		}
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO hook_stats (day, hook, bucket, n) VALUES (?, ?, ?, 1)
		ON CONFLICT(day, hook, bucket) DO UPDATE SET n = n + 1`, now/Day, hook, b)
	return err
}

// Sweep applies retention in one transaction. Nothing here can lose a
// concurrent write the way the shell version's rewrite-and-rename could.
//
//   - mailboxes not joined for StaleAge are retired (never deleted, and the
//     caller's own never), keeping their unread mail
//   - archived mail is deleted ArchiveAge after archiving; unread mail never is
//   - edits, warnings, events, ended sessions and expired claims age out
//
// Before retention it picks up mail that an older, still-running session of
// the shell version wrote into mail/ since the first import (see
// importLegacyLate). That import is its own transaction and its failure does
// not stop the retention; both errors are reported.
func (s *Store) Sweep(me string, now int64) error {
	lateErr := s.Tx(func(tx *sql.Tx) error {
		_, err := importLegacyLate(tx, s.Dir, now)
		return err
	})
	return errors.Join(lateErr, s.sweep(me, now))
}

func (s *Store) sweep(me string, now int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`UPDATE agents SET retired_at = ? WHERE retired_at IS NULL AND name != ? AND joined_at <= ?`, []any{now, me, now - StaleAge}},
			{`DELETE FROM messages WHERE archived_at IS NOT NULL AND archived_at <= ?`, []any{now - ArchiveAge}},
			{`DELETE FROM touched WHERE at < ?`, []any{now - TouchedAge}},
			{`DELETE FROM warned WHERE at < ?`, []any{now - 2*Day}},
			{`DELETE FROM events WHERE at < ?`, []any{now - EventAge}},
			{`UPDATE sessions SET ended_at = seen_at WHERE ended_at IS NULL AND seen_at < ?`, []any{now - SessionStale}},
			{`DELETE FROM sessions WHERE ended_at IS NOT NULL AND ended_at < ?`, []any{now - EventAge}},
			{`DELETE FROM claims WHERE expires_at < ?`, []any{now - ClaimKeep}},
			{`DELETE FROM hook_stats WHERE day < ?`, []any{now/Day - 90}},
		}
		for _, st := range stmts {
			if _, err := tx.Exec(st.q, st.args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// IsNotFound reports whether err means a row did not exist.
func IsNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }
