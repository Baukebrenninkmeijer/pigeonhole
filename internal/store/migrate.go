package store

import (
	"bufio"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
)

// MigrationResult counts what was imported from the shell version's files.
type MigrationResult struct {
	Agents, Retired, Unread, Archived, Sessions, Touched, Events int
}

func (r *MigrationResult) String() string {
	return fmt.Sprintf("%d mailboxes (%d retired), %d unread and %d archived messages, %d sessions, %d edits, %d events",
		r.Agents, r.Retired, r.Unread, r.Archived, r.Sessions, r.Touched, r.Events)
}

type legacyMsg struct {
	to, name, from, body string
	created, archived    int64
	path                 string
}

// migrateLegacy imports $HOLE/mail and $HOLE/events.log into a fresh
// database. It runs inside the transaction that creates the schema, so it
// either happens completely, exactly once, or not at all; concurrent first
// runs serialize on the write lock and the loser finds the schema in place.
// The old files are only read, never moved or deleted, so the shell version
// can be reinstalled against them to roll back.
func migrateLegacy(tx *sql.Tx, hole string, now int64) (*MigrationResult, error) {
	mail := filepath.Join(hole, "mail")
	if fi, err := os.Stat(mail); err != nil || !fi.IsDir() {
		return nil, nil
	}
	res := &MigrationResult{}
	var msgs []legacyMsg
	type marks struct{ notified, stop map[string]bool }
	boxMarks := map[string]marks{}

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
		if b, err := os.ReadFile(filepath.Join(dir, ".status")); err == nil {
			status = SanitizeStatus(string(b))
		}
		r, err := tx.Exec(`INSERT OR IGNORE INTO agents (name, joined_at, status, status_at, retired_at) VALUES (?, ?, ?, ?, ?)`,
			name, joined, status, mtime(filepath.Join(dir, ".status")), retiredAt)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 1 {
			res.Agents++
			if retired {
				res.Retired++
			}
		}
		m := marks{readSet(filepath.Join(dir, ".notified")), readSet(filepath.Join(dir, ".stopblocked"))}
		if old, ok := boxMarks[name]; ok {
			for k := range m.notified {
				old.notified[k] = true
			}
			for k := range m.stop {
				old.stop[k] = true
			}
		} else {
			boxMarks[name] = m
		}
		for _, sub := range []string{"", "read"} {
			entries, _ := os.ReadDir(filepath.Join(dir, sub))
			for _, e := range entries {
				if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".md") || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				p := filepath.Join(dir, sub, e.Name())
				lm, ok := parseLegacy(p, e.Name(), name)
				if !ok {
					continue
				}
				if sub == "read" {
					lm.archived = mtime(p)
					if lm.archived == 0 {
						lm.archived = now
					}
				}
				msgs = append(msgs, lm)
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
	// one's liveness and status win, and both boxes' mail lands in it.
	if err := boxes(mail, false); err != nil {
		return nil, err
	}
	if err := boxes(filepath.Join(mail, ".retired"), true); err != nil {
		return nil, err
	}

	// Insert in send order, so ids carry the same chronology the filenames
	// did and every later notice compares against a monotonic id.
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].created != msgs[j].created {
			return msgs[i].created < msgs[j].created
		}
		return msgs[i].name < msgs[j].name
	})
	maxNotified := map[string]int64{}
	maxStop := map[string]int64{}
	for _, m := range msgs {
		var archived any
		if m.archived > 0 {
			archived = m.archived
		}
		r, err := tx.Exec(`INSERT OR IGNORE INTO messages (from_agent, to_agent, body, created_at, archived_at, legacy_name)
			VALUES (?, ?, ?, ?, ?, ?)`, m.from, m.to, m.body, m.created, archived, m.name)
		if err != nil {
			return nil, err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			continue
		}
		id, _ := r.LastInsertId()
		if _, err := tx.Exec(`UPDATE messages SET thread_id = id WHERE id = ?`, id); err != nil {
			return nil, err
		}
		if m.archived > 0 {
			res.Archived++
			continue
		}
		res.Unread++
		mk := boxMarks[m.to]
		if mk.notified[m.name] && id > maxNotified[m.to] {
			maxNotified[m.to] = id
		}
		if mk.stop[m.name] && id > maxStop[m.to] {
			maxStop[m.to] = id
		}
	}
	// What the old hooks already announced stays announced. A high-water mark
	// is coarser than the old set, so an unannounced message older than an
	// announced one is folded in; after migration ids only grow, and the
	// distinction stops existing.
	for name, id := range maxNotified {
		if _, err := tx.Exec(`UPDATE agents SET notified_id = ? WHERE name = ?`, id, name); err != nil {
			return nil, err
		}
	}
	for name, id := range maxStop {
		if _, err := tx.Exec(`UPDATE agents SET stop_id = ? WHERE name = ?`, id, name); err != nil {
			return nil, err
		}
	}

	err := forLines(filepath.Join(hole, "events.log"), func(line string) error {
		f := strings.SplitN(line, "\t", 4)
		if len(f) < 3 {
			return nil
		}
		at, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil || f[1] == "" {
			return nil
		}
		arg := ""
		if len(f) == 4 {
			arg = f[3]
		}
		if _, err := tx.Exec(`INSERT INTO events (at, event, agent, arg) VALUES (?, ?, ?, ?)`, at, f[1], identity.Sanitize(f[2]), flatten(arg)); err != nil {
			return err
		}
		res.Events++
		return nil
	})
	if err != nil {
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

// parseLegacy reads one shell-era message: "---\nfrom: X\nat: T\n---\n\nbody".
// The sender comes from the from: line, else from the filename
// (<date>-<time>-<random>-<pid>-<sender>.md); either way it is sanitized,
// because anyone could drop a file into a mailbox directory.
func parseLegacy(path, name, to string) (legacyMsg, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return legacyMsg{}, false
	}
	if len(b) > MaxBody {
		b = b[:MaxBody]
	}
	m := legacyMsg{to: to, name: name, path: path, body: string(b)}
	text := string(b)
	if strings.HasPrefix(text, "---\n") {
		if end := strings.Index(text[4:], "\n---\n"); end >= 0 {
			for _, l := range strings.Split(text[4:4+end], "\n") {
				k, v, ok := strings.Cut(l, ":")
				if !ok {
					continue
				}
				v = strings.TrimSpace(v)
				switch strings.TrimSpace(k) {
				case "from":
					m.from = v
				case "at":
					if t, err := time.Parse(time.RFC3339, v); err == nil {
						m.created = t.Unix()
					}
				}
			}
			m.body = strings.TrimPrefix(text[4+end+5:], "\n")
		}
	}
	if m.from == "" {
		parts := strings.SplitN(strings.TrimSuffix(name, ".md"), "-", 5)
		if len(parts) == 5 {
			m.from = parts[4]
		}
	}
	if m.from == "" {
		m.from = "unknown"
	}
	m.from = identity.Sanitize(m.from)
	if m.created == 0 {
		m.created = mtime(path)
	}
	return m, true
}

func mtime(p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return fi.ModTime().Unix()
}

func readSet(p string) map[string]bool {
	set := map[string]bool{}
	forLines(p, func(l string) error {
		if l != "" {
			set[l] = true
		}
		return nil
	})
	return set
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
