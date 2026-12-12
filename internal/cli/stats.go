package cli

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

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

func (a *App) report() (*store.Report, error) {
	s, err := a.db()
	if err != nil {
		return nil, err
	}
	return s.Report(a.now())
}

func (a *App) stats() error {
	r, err := a.report()
	if err != nil {
		return err
	}
	writeStats(a.Stdout, r)
	return nil
}

func writeStats(w io.Writer, r *store.Report) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	t := r.Totals
	p("agents")
	p("  mailboxes         %d (%d retired)", r.Mailboxes, r.Retired)
	p("  on the roster     %d, %d with a status (%s)", r.Live, r.LiveWithStatus, pct(r.LiveWithStatus, r.Live))
	p("  shared worktrees  %d had more than one session at once; most at once: %d%s", r.SharedMailboxes, r.MaxConcurrency, paren(r.MaxConcurrentBox))
	p("mail")
	p("  unread now        %d (%d older than a day)", r.Unread, r.UnreadOver1d)
	ages := make([]string, len(r.Aging))
	for i, b := range r.Aging {
		ages[i] = fmt.Sprintf("%s %d", b.Label, b.N)
	}
	p("  unread by age     %s", strings.Join(ages, ", "))
	p("  read rate         %s of mail on disk has been archived", pct(r.Archived, r.Archived+r.Unread))
	if r.LogSince == 0 {
		p("  (no events yet: the numbers below start with the first message)")
		return
	}
	p("  sent              %d total, %d in 7 days", t["send"], r.Last7["send"])
	p("  archived          %d total, %d in 7 days", t["archive"], r.Last7["archive"])
	if n := len(r.ReadLatency); n > 0 {
		p("  time to read      median %s, p90 %s over %d message(s)", dur(store.Median(r.ReadLatency)), dur(store.Percentile(r.ReadLatency, 0.9)), n)
		p("  ... by mailbox    single-session median %s (%d), shared median %s (%d)",
			dur(store.Median(r.LatencySingle)), len(r.LatencySingle), dur(store.Median(r.LatencyShared)), len(r.LatencyShared))
	}
	p("  unread, shared    %d unread in mailboxes that several sessions share", r.UnreadShared)
	if r.Received > 0 {
		p("  replied           %d of %d (%s), median time to reply %s", r.Replied, r.Received, pct(r.Replied, r.Received), dur(store.Median(r.ReplyLatency)))
	}
	f := r.Funnel
	p("delivery funnel")
	p("  sent              %d", f.Sent)
	p("  noticed           %d (%s)  via prompt %d, post-tool %d, stop %d, session start %d", f.Noticed, pct(f.Noticed, f.Sent),
		r.Funnel.ByChannel["prompt"], r.Funnel.ByChannel["post-tool"], t["block"], r.Funnel.ByChannel["session-start"])
	p("  read              %d (%s)", f.Read, pct(f.Read, f.Sent))
	p("  replied           %d (%s)", f.Replied, pct(f.Replied, f.Sent))
	p("delivery")
	p("  mail notices      %d (%d followed by an archive within 30 min)", t["notify"], r.NoticesActedArchive)
	p("  notices ignored   %d of %d by the session that saw them (no read or archive within 30 min)", r.NoticesUnacted, r.NoticesWithSession)
	p("  stops blocked     %d", t["block"])
	p("coordination")
	p("  status updates    %d, %d in 7 days", t["status"], r.Last7["status"])
	p("  files edited      %d edit(s) tracked", t["edit"])
	p("  collision warns   %d", t["warn"])
	p("  warns answered    %d followed by a message to that peer within 10 min", r.WarningsCoordinated)
	p("  claims            %d active, %d expired, %d guard block(s)", r.ClaimsActive, r.ClaimsExpired, t["guard-block"])
	p("  sessions          %d joins, %d ends", t["join"], t["end"])
	if len(r.Hooks) > 0 {
		p("hook health")
		for _, h := range r.Hooks {
			p("  %-17s %d runs (%d in 7 days), p50 %s, p95 %s", h.Hook, h.N, h.N7, h.P50, h.P95)
		}
	}
	if len(r.OldestUnread) > 0 {
		p("oldest unread")
		for _, m := range r.OldestUnread {
			gone := ""
			if m.Gone {
				gone = "  (recipient off the roster)"
			}
			p("  %-5s %-28s from %-24s %s%s", fmt.Sprint(m.ID), m.To, m.From, hms(m.Age), gone)
		}
	}
	if len(r.Agents) > 0 {
		p("agents")
		p("  %-28s %5s %5s %6s %8s %5s %9s  %s", "name", "sent", "recv", "read", "ttr", "sess", "last seen", "status")
		for i, ag := range r.Agents {
			if i == 25 {
				p("  ... and %d more", len(r.Agents)-25)
				break
			}
			flag := ""
			if ag.Gone {
				flag = "  [gone, has unread mail]"
			}
			ttr := "-"
			if ag.MedianRead >= 0 {
				ttr = dur(ag.MedianRead)
			}
			p("  %-28s %5d %5d %6s %8s %5d %9s  %s%s", clip(ag.Name, 28), ag.Sent, ag.Received, pct(ag.Archived, ag.Received), ttr,
				ag.Sessions, hms(r.Now-ag.LastSeen), clip(ag.Status, 50), flag)
		}
	}
	if len(r.TopSenders) > 0 {
		p("top senders")
		for i, c := range r.TopSenders {
			if i == 5 {
				break
			}
			p("  %-5d %s", c.N, c.Label)
		}
	}
	p("log since         %s", time.Unix(r.LogSince, 0).Format("2006-01-02"))
}

func paren(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
