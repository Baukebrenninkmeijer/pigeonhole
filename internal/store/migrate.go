package store

import (
	"bufio"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
)

// MigrationResult counts what was imported from the shell version's files.
type MigrationResult struct {
	Agents, Retired, Sessions, Touched int
}

func (r *MigrationResult) String() string {
	return fmt.Sprintf("%d worktrees (%d retired) with their status, %d sessions, %d edits",
		r.Agents, r.Retired, r.Sessions, r.Touched)
}

// migrateLegacy imports the board from $HOLE/mail into a fresh database:
// each mailbox directory becomes an agent with its .status, its sessions
// and its recent edits. Mail is not imported; it lives in the hub now. It
// runs inside the transaction that creates the schema, so it happens
// completely, exactly once, or not at all; concurrent first runs serialize
// on the write lock and the loser finds the schema in place. The old files
// are only read, never moved or deleted.
func migrateLegacy(tx *sql.Tx, hole string, now int64) (*MigrationResult, error) {
	mail := filepath.Join(hole, "mail")
	if fi, err := os.Stat(mail); err != nil || !fi.IsDir() {
		return nil, nil
	}
	res := &MigrationResult{}
	importBox := func(dir, name string, retired bool) error {
		joined := mtime(filepath.Join(dir, ".joined"))
		if joined == 0 {
			joined = mtime(dir)
		}
		var retiredAt any
		if retired {
			retiredAt = now
		}
		status := ""
		statusFile := filepath.Join(dir, ".status")
		if b, err := os.ReadFile(statusFile); err == nil {
			status = SanitizeStatus(string(b))
		}
		r, err := tx.Exec(`INSERT OR IGNORE INTO agents (name, joined_at, status, status_at, retired_at) VALUES (?, ?, ?, ?, ?)`,
			name, joined, status, mtime(statusFile), retiredAt)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 1 {
			res.Agents++
			if retired {
				res.Retired++
			}
		}
		if entries, err := os.ReadDir(filepath.Join(dir, ".sessions")); err == nil {
			for _, e := range entries {
				if !e.Type().IsRegular() {
					continue
				}
				t := mtime(filepath.Join(dir, ".sessions", e.Name()))
				r, err := tx.Exec(`INSERT OR IGNORE INTO sessions (agent, session_id, started_at, seen_at) VALUES (?, ?, ?, ?)`,
					name, SanitizeSession(e.Name()), t, t)
				if err != nil {
					return err
				}
				if n, _ := r.RowsAffected(); n == 1 {
					res.Sessions++
				}
			}
		}
		return forLines(filepath.Join(dir, ".touched"), func(line string) error {
			f := strings.Split(line, "\t")
			if len(f) != 3 {
				return nil
			}
			at, err := strconv.ParseInt(f[0], 10, 64)
			if err != nil || f[1] == "" || f[2] == "" {
				return nil // a peer's file is untrusted: only plain integers count
			}
			if _, err := tx.Exec(`INSERT INTO touched (agent, repo_key, relpath, at) VALUES (?, ?, ?, ?)`, name, f[1], f[2], at); err != nil {
				return err
			}
			res.Touched++
			return nil
		})
	}
	boxes := func(root string, retired bool) error {
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if err := importBox(filepath.Join(root, e.Name()), identity.Sanitize(e.Name()), retired); err != nil {
				return err
			}
		}
		return nil
	}
	// Live mailboxes first: if a name exists both live and retired, the live
	// one's liveness and status win.
	if err := boxes(mail, false); err != nil {
		return nil, err
	}
	if err := boxes(filepath.Join(mail, ".retired"), true); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES ('migrated_at', ?), ('migrated_from', ?), ('migrated_counts', ?)`,
		strconv.FormatInt(now, 10), mail, res.String()); err != nil {
		return nil, err
	}
	if err := logTx(tx, now, "migrate", "", "", 0, res.String()); err != nil {
		return nil, err
	}
	return res, nil
}

func mtime(p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return fi.ModTime().Unix()
}

func forLines(p string, fn func(string) error) error {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		if err := fn(sc.Text()); err != nil {
			return err
		}
	}
	return nil
}
