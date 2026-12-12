// Package cli is the pigeonhole command line: the subcommands agents run and
// the `hook <event>` entry points Claude Code runs.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

// Version is the plugin version this binary belongs to.
const Version = "1.0.0"

// App is one invocation. Everything it touches from the outside world is a
// field, so tests can run it in-process against a temp HOME.
type App struct {
	Home   string
	Cwd    string // physical working directory
	PWD    string // logical working directory ($PWD), used for the name outside git
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Now    func() time.Time
	Getenv func(string) string
	// Launcher is the path ~/.pigeonhole/bin/pigeonhole should point at. The
	// sh launcher exports it; a bare binary falls back to its own path.
	Launcher string

	who    *identity.Who
	store  *store.Store
	hubCfg *hub.Config
}

// FromEnv builds an App for a real process.
func FromEnv() *App {
	cwd, _ := os.Getwd()
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	launcher := os.Getenv("PIGEONHOLE_LAUNCHER")
	if launcher == "" {
		launcher = launcherFor(os.Executable())
	}
	return &App{
		Home: home, Cwd: cwd, PWD: logicalPWD(os.Getenv("PWD"), cwd),
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		Now: time.Now, Getenv: os.Getenv, Launcher: launcher,
	}
}

// logicalPWD returns $PWD only when it names the very directory the process
// is in. A stale or inherited $PWD (a parent's, or one left over after a
// chdir) would otherwise name the mailbox outside git after the wrong place.
func logicalPWD(pwd, cwd string) string {
	if pwd == "" {
		return ""
	}
	a, err := os.Stat(pwd)
	if err != nil {
		return ""
	}
	b, err := os.Stat(cwd)
	if err != nil || !os.SameFile(a, b) {
		return ""
	}
	return pwd
}

// launcherFor finds the sh launcher next to a binary that was run directly:
// bin/.build/pigeonhole-<version> belongs to bin/pigeonhole. The stable
// symlink must point at the launcher, whose name never changes. An installed
// binary (~/.local/bin/pigeonhole) has no launcher next to it; the launcher
// that started it passes PIGEONHOLE_LAUNCHER instead.
func launcherFor(exe string, err error) string {
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	dir := filepath.Dir(exe)
	if filepath.Base(dir) == ".build" {
		cand := filepath.Join(filepath.Dir(dir), "pigeonhole")
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	return exe
}

// usageError prints the usage line as well as the message.
type usageError string

func (u usageError) Error() string { return "usage: pigeonhole " + string(u) }

// Main runs one command and returns the process exit code.
func (a *App) Main(args []string) int {
	defer a.close()
	cmd := ""
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if cmd == "hook" {
		return a.Hook(args) // always 0: a failing hook must never block the user
	}
	err := a.dispatch(cmd, args)
	if err == nil {
		return 0
	}
	var ec exitCode
	if errors.As(err, &ec) {
		return int(ec)
	}
	fmt.Fprintf(a.Stderr, "pigeonhole: %s\n", err)
	return 1
}

// exitCode ends a command with a status and no further message.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit %d", int(e)) }

func (a *App) dispatch(cmd string, args []string) error {
	switch cmd {
	case "whoami":
		fmt.Fprintln(a.Stdout, a.me().Name)
		return nil
	case "join":
		return a.join()
	case "peers":
		return a.peers()
	case "board", "who":
		return a.board()
	case "status":
		return a.status(args)
	case "check":
		return a.check()
	case "inbox":
		return a.inbox()
	case "read":
		return a.read(args)
	case "send", "ask", "post":
		return a.send(cmd, args)
	case "reply":
		return a.reply(args)
	case "archive":
		return a.archive(args)
	case "thread":
		return a.thread(args)
	case "search":
		return a.search(args)
	case "hub":
		return a.hubCmd(args)
	case "touch":
		return a.touchCmd(args)
	case "touched":
		return a.touchedCmd(args)
	case "claim":
		return a.claim(args)
	case "unclaim":
		return a.unclaim(args)
	case "claims":
		return a.claims()
	case "guard":
		return a.guard(args)
	case "stats":
		return a.stats()
	case "dashboard":
		return a.dashboard()
	case "log":
		return a.logCmd(args)
	case "sweep":
		return a.sweep()
	case "doctor":
		return a.doctor()
	case "version", "--version", "-v":
		fmt.Fprintf(a.Stdout, "pigeonhole %s\n", Version)
		return nil
	case "help", "--help", "-h":
		fmt.Fprint(a.Stdout, helpText)
		return nil
	}
	fmt.Fprint(a.Stderr, helpText)
	return exitCode(1)
}

const helpText = `pigeonhole: hub mail and a local status board for parallel coding agents

identity and board (local)
  whoami                  this worktree's name (lowercased on the hub)
  join                    put this worktree on the board
  board | who             recently active worktrees and what each is working on
  peers                   recently active worktrees, names only
  status [text]           set what you are working on (text or one line on stdin)

mail (through the hub)
  check                   unread message ids, one per line; nothing means no mail
  inbox                   unread mail with id, kind, sender, age and first line
  read [id...]            print messages (all unread when no id); does not archive
  send <agent> [-s subj]  a note; text on stdin; prints the message id
  ask <agent> [-s subj]   a task for another agent (hermes, codex, ...)
  post [room]             a post to a room (default: all)
  reply <id> [-s subj]    text on stdin; goes to that message's sender, same thread
  archive <id>...         mark messages read once you have acted on them
  thread <id>             the conversation a message belongs to (received mail)
  search <text>           your received mail, read or not
  hub login <url> [token] save the hub address and token (token on stdin if omitted)
  hub status              configuration, connectivity and the outbox
  hub agents              every agent the hub knows, not just worktrees

  When the hub is unreachable, send/ask/post/reply queue the message locally
  and print "queued (hub unreachable)"; the next successful hub call sends it.

collisions (local)
  touch <path>            record that you edited a file (the hook does this)
  touched <path>          who else edited it in the last 4 hours
  claim <path> [hours]    advisory hold on a file or directory (default 4h)
  unclaim <path> | --all  release your claims
  claims                  every live claim
  guard install|uninstall a pre-commit hook that refuses commits on claimed files
  guard check             what that hook runs

housekeeping
  stats                   hub mail numbers and local collision and hook numbers
  dashboard               the same as a self-contained HTML page; prints its path
  log <event> [arg]       append to the local event log
  sweep                   retire stale worktrees, trim old local records
  doctor                  check the install
  hook <event>            Claude Code hook entry point
  version
`

func (a *App) close() {
	if a.store != nil {
		a.store.Close()
		a.store = nil
	}
}

func (a *App) now() int64 { return a.Now().Unix() }

func (a *App) me() identity.Who {
	if a.who == nil {
		w := identity.Whoami(a.Cwd, a.PWD)
		a.who = &w
	}
	return *a.who
}

// session is the Claude Code session running this command, when the client
// exposes one, so reads and archives can be attributed to a session.
func (a *App) session() string {
	return store.SanitizeSession(a.Getenv("CLAUDE_CODE_SESSION_ID"))
}

func (a *App) db() (*store.Store, error) { return a.dbWith(store.CLIOptions) }

// dbWith opens (creating if needed) the store with the given waiting limits;
// hooks pass the short ones.
func (a *App) dbWith(o store.OpenOptions) (*store.Store, error) {
	if a.store != nil {
		return a.store, nil
	}
	s, err := store.OpenWith(a.Home, o)
	if err != nil {
		return nil, err
	}
	if s.Migrated != nil {
		fmt.Fprintf(a.Stderr, "pigeonhole: imported the old board (%s). Mail now lives in the hub; the old files under %s are untouched.\n",
			s.Migrated, filepath.Join(s.Dir, "mail"))
	}
	a.store = s
	return s, nil
}

// readStdin reads stdin up to limit bytes, failing when there is more.
func (a *App) readStdin(limit int) (string, error) {
	b, err := io.ReadAll(io.LimitReader(a.Stdin, int64(limit)+1))
	if err != nil {
		return "", err
	}
	if len(b) > limit {
		return "", fmt.Errorf("input is larger than %d bytes", limit)
	}
	return string(b), nil
}

func ago(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	return hms(sec)
}

// hms formats a duration the way the shell version did: XdYh, XhYm or Xm.
func hms(s int64) string {
	switch {
	case s >= store.Day:
		return fmt.Sprintf("%dd%dh", s/store.Day, s%store.Day/3600)
	case s >= 3600:
		return fmt.Sprintf("%dh%dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dm", s/60)
}

func iso(t int64) string { return time.Unix(t, 0).UTC().Format("2006-01-02T15:04:05Z") }

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func repoName(repoKey string) string {
	_, name, ok := strings.Cut(repoKey, "-")
	if !ok {
		return repoKey
	}
	return name
}
