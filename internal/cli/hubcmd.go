package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
)

func (a *App) hubCmd(args []string) error {
	if len(args) == 0 {
		return usageError("hub login <url> [token] | status | agents")
	}
	switch args[0] {
	case "login":
		return a.hubLogin(args[1:])
	case "status":
		return a.hubStatus()
	case "agents":
		return a.hubAgents()
	}
	return usageError("hub login <url> [token] | status | agents")
}

// hubLogin writes ~/.pigeonhole/hub.env (mode 0600). The token may come as
// an argument or, to keep it out of shell history and ps, on stdin.
func (a *App) hubLogin(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return usageError("hub login <url> [token]  (token as an argument or on stdin)")
	}
	token := ""
	if len(args) == 2 {
		token = args[1]
	} else {
		in, err := a.readStdin(4096)
		if err != nil {
			return err
		}
		token = strings.TrimSpace(in)
	}
	p, err := hub.Save(a.Home, args[0], token)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "saved %s (mode 0600). Check it with: pigeonhole hub status\n", p)
	if a.Getenv("PIGEONHOLE_HUB_TOKEN") != "" || a.Getenv("PIGEONHOLE_HUB_URL") != "" {
		fmt.Fprintln(a.Stdout, "note: PIGEONHOLE_HUB_URL or PIGEONHOLE_HUB_TOKEN is set in this environment and overrides the file")
	}
	return nil
}

// hubStatus shows the configuration (never the token), whether the hub
// answers, and the outbox. It exits nonzero when the hub cannot be used.
func (a *App) hubStatus() error {
	cfg := a.hubConfig()
	say := func(k, v string) { fmt.Fprintf(a.Stdout, "%-9s %s\n", k, v) }
	if cfg.URL == "" {
		say("url:", "MISSING; run: pigeonhole hub login <url> <token>")
	} else {
		say("url:", cfg.URL)
	}
	switch {
	case cfg.Token == "":
		say("token:", "MISSING; run: pigeonhole hub login <url> <token>")
	case cfg.Source == "env":
		say("token:", "set (from PIGEONHOLE_HUB_TOKEN)")
	default:
		say("token:", "set (from "+cfg.Source+")")
	}
	say("as:", a.as())
	bad := !cfg.Configured()
	if !bad {
		c, _ := a.hubClient()
		ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
		start := time.Now()
		u, err := c.Unread(ctx, a.as())
		cancel()
		if err != nil {
			say("hub:", "UNREACHABLE: "+err.Error())
			bad = true
		} else {
			say("hub:", fmt.Sprintf("ok in %d ms, %d unread", time.Since(start).Milliseconds(), u.Unread))
			a.flushQuietly(c, flushBudget)
		}
	}
	if s, err := a.db(); err == nil {
		q, sent, failed, _ := s.OutboxCounts()
		say("outbox:", fmt.Sprintf("%d queued, %d sent in the last week, %d refused", q, sent, failed))
		rows, why, _ := s.Failed(5)
		for i, r := range rows {
			to := r.Recipient
			if to == "" {
				to = "(room)"
			}
			fmt.Fprintf(a.Stdout, "  refused: %s to %s at %s: %s\n", r.Kind, to, iso(r.CreatedAt), clip(why[i], 160))
		}
	}
	if bad {
		return exitCode(1)
	}
	return nil
}

// hubAgents lists every agent the hub knows, including the ones that are not
// Claude Code worktrees (hermes, codex, ...), which `board` cannot show.
func (a *App) hubAgents() error {
	var ags []hub.Agent
	if err := a.call(func(ctx context.Context, c *hub.Client) error {
		var err error
		ags, err = c.Agents(ctx)
		return err
	}); err != nil {
		return err
	}
	now := a.now()
	for _, g := range ags {
		seen := "never"
		if g.LastSeen > 0 {
			seen = ago(now-int64(g.LastSeen)) + " ago"
		}
		line := fmt.Sprintf("%-28s %-12s %10s", identity.Sanitize(g.Name), identity.Sanitize(g.Client), seen)
		if g.Status != nil && *g.Status != "" {
			line += "  " + clip(strings.Join(strings.Fields(*g.Status), " "), 80)
		}
		fmt.Fprintln(a.Stdout, line)
	}
	return nil
}

// postStatus copies a status line to the hub, best effort: the hub's board
// is a nicety, the local one drives collision warnings.
func (a *App) postStatus(text string, timeout time.Duration) {
	c, err := a.hubClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	err = c.Status(ctx, a.as(), text)
	if err != nil && !errors.Is(err, hub.ErrNotConfigured) {
		a.debug(err)
	}
}
