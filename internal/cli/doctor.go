package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

// doctor reports rather than mutates: it never creates the database or a
// mailbox, so it is safe to run on a broken install. It exits nonzero when
// anything it checks looks wrong.
func (a *App) doctor() error {
	bad := false
	say := func(k, v string) { fmt.Fprintf(a.Stdout, "%-11s %s\n", k, v) }

	exe, _ := os.Executable()
	say("binary:", fmt.Sprintf("%s (pigeonhole %s, %s, %s/%s)", exe, Version, runtime.Version(), runtime.GOOS, runtime.GOARCH))
	if a.Launcher != "" && a.Launcher != exe {
		say("launcher:", a.Launcher)
	}

	hole := store.HoleDir(a.Home)
	link := filepath.Join(hole, "bin", "pigeonhole")
	target, err := os.Readlink(link)
	switch {
	case err != nil:
		say("symlink:", "MISSING at "+link+"; start a new session to let the hook create it")
		bad = true
	case !executable(target):
		say("symlink:", "STALE, points at "+target+" which is not executable")
		bad = true
	default:
		say("symlink:", link+" -> "+target)
	}

	legacy := filepath.Join(hole, "mail")
	s, err := store.OpenExisting(a.Home)
	if err != nil {
		if fi, e := os.Stat(legacy); e == nil && fi.IsDir() {
			say("store:", "MISSING at "+filepath.Join(hole, store.DBName)+"; the old mail/ tree is there and any command other than doctor imports its board")
		} else {
			say("store:", "MISSING at "+filepath.Join(hole, store.DBName)+"; nothing has joined yet")
		}
		bad = true
	} else {
		a.store = s
		var mode string
		s.DB.QueryRow("PRAGMA journal_mode").Scan(&mode)
		say("store:", fmt.Sprintf("%s (journal %s)", s.Path, mode))
		if at := s.Meta("migrated_at"); at != "" {
			say("migrated:", s.Meta("migrated_counts")+" from "+s.Meta("migrated_from")+"; the old files are kept for rollback")
		}
	}

	w := a.me()
	if w.InGit {
		if s != nil {
			if ag, _ := s.Agent(w.Name); ag != nil && !ag.Retired {
				say("you:", w.Name)
			} else {
				say("you:", w.Name+" (not on the board yet; run 'join')")
				bad = true
			}
		} else {
			say("you:", w.Name+" (not on the board yet; run 'join')")
		}
	} else {
		say("you:", "not in a git repo; identity would be '"+w.Name+"' from the directory name")
	}

	if s != nil {
		now := a.now()
		var roster, quiet, stale, retired int
		agents, _ := s.Agents()
		for _, ag := range agents {
			switch {
			case ag.Retired:
				retired++
			case ag.JoinedAt > now-store.BoardAge:
				if ag.Name != w.Name {
					roster++
				}
			default:
				quiet++
				if ag.JoinedAt <= now-store.StaleAge {
					stale++
				}
			}
		}
		say("roster:", fmt.Sprintf("%d peer(s) joined in the last %d day(s)", roster, store.BoardAge/store.Day))
		say("off roster:", fmt.Sprintf("%d quiet", quiet))
		say("stale:", fmt.Sprintf("%d awaiting retirement", stale))
		say("retired:", fmt.Sprintf("%d worktree(s)", retired))
	}

	// Mail is only as good as the hub connection.
	cfg := a.hubConfig()
	if c, err := hub.New(cfg); err != nil {
		say("hub:", "NOT CONFIGURED; run: pigeonhole hub login <url> <token>")
		bad = true
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
		u, err := c.Unread(ctx, a.as())
		cancel()
		if err != nil {
			say("hub:", cfg.URL+" UNREACHABLE: "+err.Error())
			bad = true
		} else {
			say("hub:", fmt.Sprintf("%s ok, %d unread for %s", cfg.URL, u.Unread, a.as()))
		}
	}
	if s != nil {
		q, _, failed, _ := s.OutboxCounts()
		say("outbox:", fmt.Sprintf("%d queued, %d refused by the hub (see 'hub status')", q, failed))
	}

	// The hook is registered by whichever client loaded the plugin, so this
	// can only report what it can see, not prove the hook will fire.
	found := false
	for _, f := range []string{filepath.Join(a.Home, ".claude", "settings.json"), filepath.Join(a.Home, ".claude", "plugins", "installed_plugins.json")} {
		if b, err := os.ReadFile(f); err == nil && bytes.Contains(b, []byte("pigeonhole")) {
			found = true
		}
	}
	if found {
		say("hook:", "pigeonhole referenced in Claude Code config")
	} else {
		say("hook:", "NOT FOUND in Claude Code config; install the plugin, or run 'join' by hand each session")
		bad = true
	}

	if bad {
		say("result:", "problems above")
		return exitCode(1)
	}
	say("result:", "ok")
	return nil
}

func executable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}
