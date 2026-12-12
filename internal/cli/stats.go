package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

// statsDays is the window the hub's mail numbers cover.
const statsDays = 14

// fullReport is what stats and the dashboard show: mail numbers from the hub
// when it answers, and the local numbers (board, collisions, claims, hooks)
// always.
type fullReport struct {
	Local  *store.Report
	Hub    *hub.Stats // nil when the hub is not configured or did not answer
	HubURL string
	HubErr string // why Hub is nil
}

func pct(a, b int) string {
	if p := store.Pct(a, b); p >= 0 {
		return fmt.Sprintf("%d%%", p)
	}
	return "n/a"
}

func dur(s int64) string {
	if s < 0 {
		return "n/a"
	}
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return hms(s)
}

// durp is dur for an optional number.
func durp(s *int64) string {
	if s == nil {
		return "n/a"
	}
	return dur(*s)
}

func (a *App) report() (*fullReport, error) {
	s, err := a.db()
	if err != nil {
		return nil, err
	}
	local, err := s.Report(a.now())
	if err != nil {
		return nil, err
	}
	r := &fullReport{Local: local, HubURL: a.hubConfig().URL}
	c, err := a.hubClient()
	if err != nil {
		r.HubErr = "not configured; run: pigeonhole hub login <url> <token>"
		return r, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	if r.Hub, err = c.Stats(ctx, statsDays); err != nil {
		r.HubErr = err.Error()
		return r, nil
	}
	a.flushQuietly(c, flushBudget)
	return r, nil
}

func (a *App) stats() error {
	r, err := a.report()
	if err != nil {
		return err
	}
	writeStats(a.Stdout, r)
	return nil
}

func writeStats(w io.Writer, fr *fullReport) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	if h := fr.Hub; h != nil {
		k, f := h.KPIs, h.Funnel
		p("mail (hub %s, last %d days)", fr.HubURL, h.Days)
		p("  messages          %d, %d ask(s) still unanswered", k.Messages, k.OpenAsks)
		p("  unread now        %d", k.Unread)
		ages := ""
		for _, b := range hub.AgingBuckets {
			ages += fmt.Sprintf("%s %d, ", b, h.Aging[b])
		}
		if len(ages) > 2 {
			p("  unread by age     %s", ages[:len(ages)-2])
		}
		p("  time to read      median %s", durp(k.MedianReadS))
		p("  agents            %d known, %d seen in the last day", k.Agents, k.ActiveAgents)
		p("delivery funnel")
		p("  sent              %d", f.Sent)
		p("  delivered         %d (%s)", f.Delivered, pct(f.Delivered, f.Sent))
		p("  read              %d (%s)", f.Read, pct(f.Read, f.Sent))
		p("  replied           %d (%s)", f.Replied, pct(f.Replied, f.Sent))
		for _, t := range []string{"hermes", "discord"} {
			if d, ok := h.Deliveries[t]; ok && d.Configured {
				p("  push to %-9s %d ok, %d pending, %d failed", t, d.OK, d.Pending, d.Failed)
			}
		}
		if len(h.Agents) > 0 {
			p("hub agents")
			p("  %-28s %-12s %5s %5s %6s %8s %6s", "name", "client", "sent", "recv", "read", "ttr", "unread")
			for i, ag := range h.Agents {
				if i == 25 {
					p("  ... and %d more", len(h.Agents)-25)
					break
				}
				rate := "-"
				if ag.ReadRate != nil {
					rate = fmt.Sprintf("%d%%", int(*ag.ReadRate*100+0.5))
				}
				client := ""
				if ag.Client != nil {
					client = *ag.Client
				}
				p("  %-28s %-12s %5d %5d %6s %8s %6d", clip(hub.Name(ag.Name), 28), clip(hub.Name(client), 12), ag.Sent, ag.Received, rate, durp(ag.MedianReadS), ag.Unread)
			}
		}
	} else {
		p("mail              unavailable: %s", fr.HubErr)
		p("                  (hub %s; the local numbers below are current)", fr.HubURL)
	}

	r := fr.Local
	t := r.Totals
	p("board (this machine)")
	p("  worktrees         %d (%d retired)", r.Known, r.Retired)
	p("  on the roster     %d, %d with a status (%s)", r.Live, r.LiveWithStatus, pct(r.LiveWithStatus, r.Live))
	p("  shared worktrees  %d had more than one session at once; most at once: %d%s", r.SharedWorktrees, r.MaxConcurrency, paren(r.MaxConcurrentBox))
	p("  sessions          %d joins, %d ends", t["join"], t["end"])
	p("  status updates    %d, %d in 7 days", t["status"], r.Last7["status"])
	p("collisions")
	p("  files edited      %d edit(s) tracked", t["edit"])
	p("  collision warns   %d", t["warn"])
	p("  warns answered    %d followed by a message to that peer within 10 min", r.WarningsCoordinated)
	p("  claims            %d active, %d expired, %d guard block(s)", r.ClaimsActive, r.ClaimsExpired, t["guard-block"])
	if len(r.Hooks) > 0 {
		p("hook health")
		for _, h := range r.Hooks {
			p("  %-17s %d runs (%d in 7 days), p50 %s, p95 %s", h.Hook, h.N, h.N7, h.P50, h.P95)
		}
	}
	if len(r.Agents) > 0 {
		p("worktrees")
		p("  %-28s %5s %5s %5s %9s  %s", "name", "sess", "edits", "warns", "last seen", "status")
		for i, ag := range r.Agents {
			if i == 25 {
				p("  ... and %d more", len(r.Agents)-25)
				break
			}
			p("  %-28s %5d %5d %5d %9s  %s", clip(ag.Name, 28), ag.Sessions, ag.Edits, ag.Warned, hms(r.Now-ag.LastSeen), clip(ag.Status, 50))
		}
	}
	if r.LogSince > 0 {
		p("local log since   %s", time.Unix(r.LogSince, 0).Format("2006-01-02"))
	}
}

func paren(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
