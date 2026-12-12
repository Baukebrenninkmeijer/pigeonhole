// Package store is pigeonhole's local state: one SQLite database in WAL mode
// at $HOME/.pigeonhole/pigeonhole.db. Mail is not here (it lives in the hub);
// this holds what is per machine: the board, sessions, edits, claims, the
// notice marks, the outbox of sends the hub has not taken yet, and hook
// health. Every read-modify-write runs in a transaction that takes the write
// lock up front (BEGIN IMMEDIATE), which is what makes the shell version's
// race classes impossible: two hooks both announcing one arrival, a session
// list rewritten under a concurrent session-end, an outbox row sent twice.
package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite" // registers the "sqlite" driver
)

// Horizons, in seconds. Each mirrors a constant of the shell version.
const (
	Day          = 86400
	BoardAge     = 2 * Day  // joined longer ago than this: off the roster, still addressable
	StaleAge     = 31 * Day // joined longer ago than this: retired (find -mtime +30)
	CollideAge   = 4 * 3600 // a sibling's edit this recent is worth a warning
	TouchedAge   = Day      // edits only matter for CollideAge; a day is plenty of slack
	EventAge     = 90 * Day // event rows older than this are trimmed
	SessionStale = 3 * Day  // a session not seen this long is treated as crashed
	ClaimKeep    = 7 * Day  // expired claims are kept this long, for stats
	SessionTouch = 10 * 60  // the hot path refreshes a session's seen_at at most this often
	OutboxKeep   = 7 * Day  // sent or failed outbox rows are kept this long
	BusyTimeout  = 5000     // ms to wait for the write lock before failing
	HookBusy     = 300      // ms a hook waits for the write lock before skipping quietly
	DBName       = "pigeonhole.db"
)

// schemaVer is the PRAGMA user_version once the schema below exists. A fresh
// database gets the newest schema in one go (and the legacy import, once);
// an older one is brought forward one step at a time through upgrades.
var schemaVer = 2

// upgrades[n] migrates a database at user_version n to n+1, inside the
// transaction that bumps the version.
var upgrades = map[int]func(*sql.Tx) error{
	// 1 -> 2: mail moved to the hub. The notice marks were local message ids
	// and mean nothing against hub ids, so they start again from zero; the
	// outbox, the lease and the post-tool check time are new. The old
	// messages table is left as it was, unread and unwritten: nothing reads
	// it, and dropping someone's mail is not a schema step's call.
	1: func(tx *sql.Tx) error {
		for _, q := range []string{
			`ALTER TABLE agents ADD COLUMN checked_at INTEGER NOT NULL DEFAULT 0`,
			`UPDATE agents SET notified_id = 0, stop_id = 0`,
			outboxTable, leasesTable,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	},
}

// OpenOptions tune how long a caller is willing to wait.
type OpenOptions struct {
	BusyMS   int           // per-statement wait for a lock, in ms
	Retry    time.Duration // how long open itself retries on SQLITE_BUSY
	InitWait time.Duration // how long to wait for the first-creation lock
}

var (
	// CLIOptions are for commands a person or agent runs and can wait on.
	CLIOptions = OpenOptions{BusyMS: BusyTimeout, Retry: 2 * time.Second, InitWait: 10 * time.Second}
	// HookOptions are for hooks, which run after every tool call and must
	// never stall a session: a short wait, then skip quietly.
	HookOptions = OpenOptions{BusyMS: HookBusy, Retry: HookBusy * time.Millisecond, InitWait: time.Second}
)

// ErrNoDB is returned by OpenExisting when nothing has created the store yet.
var ErrNoDB = errors.New("no pigeonhole database yet")

// Store wraps the database handle.
type Store struct {
	DB   *sql.DB
	Dir  string // $HOME/.pigeonhole
	Path string // the database file
	// Migrated is set when this Open imported a legacy mail/ tree's board.
	Migrated *MigrationResult
}

// Dir returns $HOME/.pigeonhole for a given home.
func HoleDir(home string) string { return filepath.Join(home, ".pigeonhole") }

// Open opens (creating if needed) the store under home. A fresh database is
// given its schema and, if a legacy $HOME/.pigeonhole/mail tree exists, the
// legacy files are imported in the same transaction.
func Open(home string) (*Store, error) { return OpenWith(home, CLIOptions) }

// OpenWith is Open with explicit waiting limits.
func OpenWith(home string, o OpenOptions) (*Store, error) {
	dir := HoleDir(home)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	return open(dir, o)
}

// OpenExisting opens the store only if its file exists. Hooks use it so that
// a client that never joined does not get a database created behind its back.
func OpenExisting(home string) (*Store, error) { return OpenExistingWith(home, CLIOptions) }

// OpenExistingWith is OpenExisting with explicit waiting limits.
func OpenExistingWith(home string, o OpenOptions) (*Store, error) {
	dir := HoleDir(home)
	if _, err := os.Stat(filepath.Join(dir, DBName)); err != nil {
		return nil, ErrNoDB
	}
	return open(dir, o)
}

func open(dir string, o OpenOptions) (*Store, error) {
	path := filepath.Join(dir, DBName)
	if needsInit(path) {
		// Many processes starting on a fresh HOME at once all try to switch
		// the file to WAL and create the schema; SQLite answers some of them
		// SQLITE_BUSY at once instead of waiting. One creator at a time, and
		// the rest find the finished database.
		unlock, err := lockInit(dir, o.InitWait)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	deadline := time.Now().Add(o.Retry)
	for {
		s, err := openOnce(dir, path, o.BusyMS)
		if err == nil || !IsBusy(err) || !time.Now().Before(deadline) {
			return s, err
		}
		time.Sleep(jitter())
	}
}

// jitter is a short random pause, so processes that collided do not collide
// again in lockstep.
func jitter() time.Duration { return time.Duration(5+rand.Intn(30)) * time.Millisecond }

// IsBusy reports whether err is SQLite saying another connection holds a lock.
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		c := se.Code() & 0xff
		return c == 5 || c == 6 // SQLITE_BUSY, SQLITE_LOCKED
	}
	m := err.Error()
	return strings.Contains(m, "SQLITE_BUSY") || strings.Contains(m, "database is locked")
}

// needsInit reports whether the database file is missing or has user_version
// 0, read straight from the header (bytes 60-63). In WAL mode the header can
// lag behind the log until a checkpoint, which only errs towards taking the
// creation lock; a non-zero value is never wrong, versions only grow.
func needsInit(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	var h [64]byte
	if n, _ := f.ReadAt(h[:], 0); n < len(h) {
		return true
	}
	return binary.BigEndian.Uint32(h[60:64]) == 0
}

func openOnce(dir, path string, busyMS int) (*Store, error) {
	q := url.Values{}
	// busy_timeout first: switching to WAL needs a lock and must wait for it.
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyMS))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection per process: every caller is a short-lived CLI or hook,
	// and one connection makes a forgotten open Rows fail loudly in tests
	// instead of quietly opening a second transaction.
	db.SetMaxOpenConns(1)
	s := &Store{DB: db, Dir: dir, Path: path}
	if err := s.ensureSchema(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

// Tx runs fn in a BEGIN IMMEDIATE transaction: the write lock is taken at the
// start, so a read followed by a write inside fn can never interleave with
// another process's write.
func (s *Store) Tx(fn func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) ensureSchema() error {
	var v int
	if err := s.DB.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v == schemaVer {
		return nil
	}
	if v > schemaVer {
		return fmt.Errorf("database %s has schema %d, newer than this binary understands (%d); update pigeonhole", s.Path, v, schemaVer)
	}
	return s.Tx(func(tx *sql.Tx) error {
		// Re-check under the write lock: two first runs race to create.
		if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		if v == schemaVer {
			return nil
		}
		if v == 0 {
			if err := s.createSchema(tx); err != nil {
				return err
			}
		} else {
			// An existing database moves forward one version at a time. The
			// legacy import is not part of this: it ran once, when the
			// database was created.
			for ; v < schemaVer; v++ {
				up := upgrades[v]
				if up == nil {
					return fmt.Errorf("no migration from schema %d to %d", v, v+1)
				}
				if err := up(tx); err != nil {
					return fmt.Errorf("migrating schema %d to %d: %w", v, v+1, err)
				}
			}
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVer))
		return err
	})
}

// createSchema builds the newest schema in an empty database and imports the
// shell version's board from its mail/ tree, exactly once: only a database
// at user_version 0 gets here.
func (s *Store) createSchema(tx *sql.Tx) error {
	for _, stmt := range schema {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("schema: %w\n%s", err, stmt)
		}
	}
	now := time.Now().Unix()
	if _, err := tx.Exec("INSERT OR REPLACE INTO meta(key, value) VALUES('created_at', ?)", fmt.Sprint(now)); err != nil {
		return err
	}
	res, err := migrateLegacy(tx, s.Dir, now)
	if err != nil {
		return fmt.Errorf("importing %s: %w", filepath.Join(s.Dir, "mail"), err)
	}
	s.Migrated = res
	return nil
}

func (s *Store) meta(key string) string {
	var v string
	s.DB.QueryRow("SELECT value FROM meta WHERE key = ?", key).Scan(&v)
	return v
}

// Meta reads a value from the meta table, "" when absent.
func (s *Store) Meta(key string) string { return s.meta(key) }

var schema = []string{
	`CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	// An agent is a worktree on this machine. joined_at is liveness and only
	// join (and status, which is a join) moves it. notified_id and stop_id are
	// high-water marks over the hub's message ids (its newest_id); ids only
	// grow, so "newest unread above the mark" is exactly "an arrival not yet
	// announced". checked_at is when a hook last asked the hub, which is what
	// holds the post-tool hook to one request a minute.
	`CREATE TABLE IF NOT EXISTS agents (
		name        TEXT PRIMARY KEY,
		repo_key    TEXT NOT NULL DEFAULT '',
		worktree    TEXT NOT NULL DEFAULT '',
		joined_at   INTEGER NOT NULL DEFAULT 0,
		status      TEXT NOT NULL DEFAULT '',
		status_at   INTEGER NOT NULL DEFAULT 0,
		retired_at  INTEGER,
		notified_id INTEGER NOT NULL DEFAULT 0,
		stop_id     INTEGER NOT NULL DEFAULT 0,
		checked_at  INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS sessions (
		agent      TEXT NOT NULL,
		session_id TEXT NOT NULL,
		started_at INTEGER NOT NULL,
		seen_at    INTEGER NOT NULL,
		ended_at   INTEGER,
		PRIMARY KEY (agent, session_id)
	)`,
	`CREATE TABLE IF NOT EXISTS touched (
		agent    TEXT NOT NULL,
		repo_key TEXT NOT NULL,
		relpath  TEXT NOT NULL,
		at       INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS touched_path ON touched (repo_key, relpath, at)`,
	// One row per warning shown, so the same peer edit or claim is announced
	// once. The primary key makes the dedupe an atomic INSERT OR IGNORE.
	`CREATE TABLE IF NOT EXISTS warned (
		agent    TEXT NOT NULL,
		peer     TEXT NOT NULL,
		kind     TEXT NOT NULL,
		repo_key TEXT NOT NULL,
		relpath  TEXT NOT NULL,
		at       INTEGER NOT NULL,
		PRIMARY KEY (agent, peer, kind, repo_key, relpath, at)
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS claims (
		repo_key   TEXT NOT NULL,
		relpath    TEXT NOT NULL,
		agent      TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (repo_key, relpath)
	)`,
	`CREATE TABLE IF NOT EXISTS events (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		at      INTEGER NOT NULL,
		event   TEXT NOT NULL,
		agent   TEXT NOT NULL DEFAULT '',
		session TEXT NOT NULL DEFAULT '',
		msg_id  INTEGER,
		arg     TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS events_at ON events (at)`,
	`CREATE INDEX IF NOT EXISTS events_kind ON events (event, at)`,
	// Hook health as a histogram, not a row per call: the post-tool hook runs
	// after every tool call of every agent, and a row each would dwarf the
	// rest of the database. One upsert of a counter is all the hot path pays.
	`CREATE TABLE IF NOT EXISTS hook_stats (
		day    INTEGER NOT NULL,
		hook   TEXT NOT NULL,
		bucket INTEGER NOT NULL,
		n      INTEGER NOT NULL,
		PRIMARY KEY (day, hook, bucket)
	) WITHOUT ROWID`,
	outboxTable,
	leasesTable,
}

// outboxTable holds sends the hub did not take because it was unreachable.
// client_id goes to the hub with the message so a resend after a timeout is
// recognisable. A row is queued while sent_id and failed_at are both NULL.
const outboxTable = `CREATE TABLE IF NOT EXISTS outbox (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	sender     TEXT NOT NULL,
	kind       TEXT NOT NULL,
	recipient  TEXT NOT NULL DEFAULT '',
	room       TEXT NOT NULL DEFAULT '',
	parent_id  INTEGER NOT NULL DEFAULT 0,
	text       TEXT NOT NULL,
	client_id  TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL,
	attempts   INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	sent_id    INTEGER,
	sent_at    INTEGER,
	failed_at  INTEGER
)`

// leasesTable is a named, expiring lock across processes. The outbox flush
// takes one so that exactly one process sends, in order.
const leasesTable = `CREATE TABLE IF NOT EXISTS leases (
	name       TEXT PRIMARY KEY,
	owner      TEXT NOT NULL,
	expires_at INTEGER NOT NULL
)`

// SanitizeStatus flattens agent-authored text to one line of safe characters,
// byte for byte as the shell version did: first line, quotes and backslashes
// dropped, anything else outside the safe set turned into a space, cut to 120
// bytes, trailing spaces trimmed. Status ends up inside hook JSON; sanitizing
// on write means every reader can treat the stored value as safe.
func SanitizeStatus(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	const safe = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789 ._,:;()/#+=@-"
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' || c == '"':
			continue
		case strings.IndexByte(safe, c) >= 0:
			out = append(out, c)
		default:
			out = append(out, ' ')
		}
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return strings.TrimRight(string(out), " ")
}

// SanitizeSession folds a Claude Code session id to [A-Za-z0-9-].
func SanitizeSession(s string) string {
	if len(s) > 128 {
		s = s[:128]
	}
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			b[i] = '-'
		}
	}
	return string(b)
}

func nullInt(v sql.NullInt64) int64 {
	if v.Valid {
		return v.Int64
	}
	return 0
}
