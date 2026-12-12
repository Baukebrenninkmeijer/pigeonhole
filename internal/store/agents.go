package store

import (
	"database/sql"
	"errors"
)

// Agent is one mailbox.
type Agent struct {
	Name       string
	RepoKey    string
	Worktree   string
	JoinedAt   int64
	Status     string
	StatusAt   int64
	Retired    bool
	NotifiedID int64
	StopID     int64
}

const agentCols = `name, repo_key, worktree, joined_at, status, status_at, retired_at, notified_id, stop_id`

func scanAgent(sc interface{ Scan(...any) error }) (Agent, error) {
	var a Agent
	var retired sql.NullInt64
	err := sc.Scan(&a.Name, &a.RepoKey, &a.Worktree, &a.JoinedAt, &a.Status, &a.StatusAt, &retired, &a.NotifiedID, &a.StopID)
	a.Retired = retired.Valid
	return a, err
}

// Agent returns one mailbox, or nil if it does not exist.
func (s *Store) Agent(name string) (*Agent, error) {
	a, err := scanAgent(s.DB.QueryRow(`SELECT `+agentCols+` FROM agents WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// Agents returns every mailbox, retired ones included.
func (s *Store) Agents() ([]Agent, error) {
	rows, err := s.DB.Query(`SELECT ` + agentCols + ` FROM agents ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func joinTx(tx *sql.Tx, name, repoKey, worktree string, now int64) error {
	_, err := tx.Exec(`INSERT INTO agents (name, repo_key, worktree, joined_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			joined_at = excluded.joined_at,
			retired_at = NULL,
			repo_key = CASE WHEN excluded.repo_key != '' THEN excluded.repo_key ELSE agents.repo_key END,
			worktree = CASE WHEN excluded.worktree != '' THEN excluded.worktree ELSE agents.worktree END`,
		name, repoKey, worktree, now)
	return err
}

// Join creates or refreshes a mailbox. Joining a retired mailbox brings it
// and its unread mail back.
func (s *Store) Join(name, repoKey, worktree, session string, now int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		if err := joinTx(tx, name, repoKey, worktree, now); err != nil {
			return err
		}
		return logTx(tx, now, "join", name, session, 0, "")
	})
}

// StartSession records a session and joins in one transaction, so a
// concurrent session-end can never see this worktree with no open session
// between the two writes and take the agent off the roster.
func (s *Store) StartSession(name, repoKey, worktree, sid string, now int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		if sid != "" {
			if _, err := tx.Exec(`INSERT INTO sessions (agent, session_id, started_at, seen_at) VALUES (?, ?, ?, ?)
				ON CONFLICT(agent, session_id) DO UPDATE SET seen_at = excluded.seen_at, ended_at = NULL`,
				name, sid, now, now); err != nil {
				return err
			}
		}
		if err := joinTx(tx, name, repoKey, worktree, now); err != nil {
			return err
		}
		return logTx(tx, now, "join", name, sid, 0, "")
	})
}

// TouchSession keeps a long-running session from looking crashed. The hot
// path calls it only when the stored seen_at is older than SessionTouch.
func (s *Store) TouchSession(name, sid string, now int64) error {
	_, err := s.DB.Exec(`INSERT INTO sessions (agent, session_id, started_at, seen_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(agent, session_id) DO UPDATE SET seen_at = excluded.seen_at`, name, sid, now, now)
	return err
}

// SessionSeen returns when a session was last seen, 0 if never.
func (s *Store) SessionSeen(name, sid string) int64 {
	var v int64
	s.DB.QueryRow(`SELECT seen_at FROM sessions WHERE agent = ? AND session_id = ?`, name, sid).Scan(&v)
	return v
}

// EndSession closes a session. Only when no other live session remains in
// the worktree is joined_at backdated past the roster horizon, so the first
// of two sessions to close cannot hide the other. With no session id it
// backdates unconditionally, as the shell version did. It reports whether the
// agent left the roster.
func (s *Store) EndSession(name, sid string, now int64) (bool, error) {
	left := false
	err := s.Tx(func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRow(`SELECT count(*) FROM agents WHERE name = ?`, name).Scan(&exists); err != nil || exists == 0 {
			return err
		}
		if sid != "" {
			if _, err := tx.Exec(`UPDATE sessions SET ended_at = ?, seen_at = ? WHERE agent = ? AND session_id = ?`, now, now, name, sid); err != nil {
				return err
			}
			var open int
			if err := tx.QueryRow(`SELECT count(*) FROM sessions WHERE agent = ? AND ended_at IS NULL AND seen_at >= ?`,
				name, now-SessionStale).Scan(&open); err != nil {
				return err
			}
			if open > 0 {
				return nil
			}
		}
		left = true
		_, err := tx.Exec(`UPDATE agents SET joined_at = ? WHERE name = ?`, now-3*Day, name)
		return err
	})
	if err == nil {
		err = s.Log("end", name, sid, 0, "", now)
	}
	return left, err
}

// SetStatus records what an agent is working on. Like the shell version it
// also counts as a join: posting a status is proof of life.
func (s *Store) SetStatus(name, repoKey, worktree, status, session string, now int64) error {
	return s.Tx(func(tx *sql.Tx) error {
		if err := joinTx(tx, name, repoKey, worktree, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE agents SET status = ?, status_at = ? WHERE name = ?`, SanitizeStatus(status), now, name); err != nil {
			return err
		}
		return logTx(tx, now, "status", name, session, 0, "")
	})
}

// Live returns the roster: mailboxes joined within BoardAge, most recent
// join first, ties broken by name so the order is stable.
func (s *Store) Live(now int64) ([]Agent, error) {
	rows, err := s.DB.Query(`SELECT `+agentCols+` FROM agents
		WHERE retired_at IS NULL AND joined_at > ? ORDER BY joined_at DESC, name`, now-BoardAge)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
