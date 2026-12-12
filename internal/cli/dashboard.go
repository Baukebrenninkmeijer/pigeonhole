package cli

import (
	_ "embed"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/hub"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

//go:embed dashboard.tmpl
var dashboardTmpl string

// dashboard writes the report as one self-contained HTML page: inline CSS
// and SVG, no scripts, no network. Every value goes through html/template,
// so an agent name or status cannot inject markup. It prints the path.
func (a *App) dashboard() error {
	r, err := a.report()
	if err != nil {
		return err
	}
	out := filepath.Join(store.HoleDir(a.Home), "dashboard.html")
	if err := writeDashboard(out, r, a.Now()); err != nil {
		return fmt.Errorf("cannot write %s: %w", out, err)
	}
	fmt.Fprintln(a.Stdout, out)
	return nil
}

func writeDashboard(path string, r *fullReport, now time.Time) error {
	t, err := template.New("d").Funcs(template.FuncMap{
		"ago": func(t int64) string {
			if t <= 0 {
				return "never"
			}
			return hms(now.Unix()-t) + " ago"
		},
	}).Parse(dashboardTmpl)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := t.Execute(f, buildView(r, now)); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// view is the report with chart geometry precomputed, so the template only
// places numbers. Hub is nil when the hub did not answer; the template then
// shows the mail section as unavailable and every local section as usual.
type view struct {
	L         *store.Report
	Hub       *hub.Stats
	HubURL    string
	HubErr    string
	Version   string
	Generated string
	LogSince  string

	TTRMedian string
	ReadRate  string
	ReplyRate string
	Funnel    []funnelStep
	Trend     trendChart
	Aging     []agingBar
	HubAgents []hubAgentRow
	MoreHub   int
	Pushes    []store.Count

	Heat         heatmap
	WarnAnswered string
	Hooks        []hookBar
	Agents       []store.AgentRow
	MoreAgents   int
}

type hubAgentRow struct {
	Name, Client, Status string
	Sent, Received       int
	Unread               int
	ReadRate, TTR        string
	LastSeen             int64
	Active               bool
}

type funnelStep struct {
	Label  string
	N      int
	Width  int // percent of sent
	OfPrev string
}

type trendChart struct {
	W, H                 int
	SendArea, ReadLine   string
	SendLine             string
	Grid                 []gridLine
	XLabels              []axisLabel
	Empty                bool
	TotalSend, TotalRead int
	LastX, LastSendY     float64
}

type gridLine struct {
	Y     float64
	Label string
}

type axisLabel struct {
	X     float64
	Label string
}

type agingBar struct {
	Label string
	N     int
	Width int
	Hot   bool
}

type heatmap struct {
	W, H   int
	Cells  []heatCell
	Rows   []axisLabel
	Cols   []axisLabel
	Empty  bool
	Legend []int
}

type heatCell struct {
	X, Y  float64
	Level int
	Title string
}

type hookBar struct {
	store.HookRow
	Width int
}

// dayPoint is one day of the trend chart.
type dayPoint struct {
	Label      string
	Sent, Read int
}

func buildView(fr *fullReport, now time.Time) view {
	r := fr.Local
	v := view{
		L: r, Hub: fr.Hub, HubURL: fr.HubURL, HubErr: fr.HubErr,
		Version:   Version,
		Generated: now.Format("Mon 2 Jan 2006, 15:04 MST"),
	}
	if r.LogSince > 0 {
		v.LogSince = time.Unix(r.LogSince, 0).Format("2 Jan 2006")
	}
	v.WarnAnswered = pct(r.WarningsCoordinated, r.Totals["warn"])
	v.Heat = buildHeat(r)
	maxRuns := 0
	for _, h := range r.Hooks {
		maxRuns = max(maxRuns, h.N)
	}
	for _, h := range r.Hooks {
		v.Hooks = append(v.Hooks, hookBar{HookRow: h, Width: h.N * 100 / max(maxRuns, 1)})
	}
	v.Agents = r.Agents
	if len(v.Agents) > 40 {
		v.MoreAgents = len(v.Agents) - 40
		v.Agents = v.Agents[:40]
	}

	h := fr.Hub
	if h == nil {
		return v
	}
	f := h.Funnel
	v.TTRMedian = durp(h.KPIs.MedianReadS)
	v.ReadRate = pct(f.Read, f.Sent)
	v.ReplyRate = pct(f.Replied, f.Sent)
	steps := []struct {
		label string
		n     int
	}{{"sent", f.Sent}, {"delivered", f.Delivered}, {"read", f.Read}, {"replied", f.Replied}}
	for i, s := range steps {
		st := funnelStep{Label: s.label, N: s.n, Width: max(store.Pct(s.n, f.Sent), 0)}
		if i > 0 {
			st.OfPrev = pct(s.n, steps[i-1].n)
		}
		v.Funnel = append(v.Funnel, st)
	}
	var days []dayPoint
	for _, d := range h.Daily {
		label := d.Day
		if t, err := time.Parse("2006-01-02", d.Day); err == nil {
			label = t.Format("2 Jan")
		}
		days = append(days, dayPoint{Label: label, Sent: d.Sent, Read: d.Read})
	}
	v.Trend = buildTrend(days)
	maxAge := 0
	for _, b := range hub.AgingBuckets {
		maxAge = max(maxAge, h.Aging[b])
	}
	for i, b := range hub.AgingBuckets {
		n := h.Aging[b]
		w := 0
		if maxAge > 0 {
			w = n * 100 / maxAge
		}
		v.Aging = append(v.Aging, agingBar{Label: b, N: n, Width: w, Hot: i == len(hub.AgingBuckets)-1 && n > 0})
	}
	for _, ag := range h.Agents {
		row := hubAgentRow{Name: hub.Name(ag.Name), Sent: ag.Sent, Received: ag.Received, Unread: ag.Unread,
			ReadRate: "–", TTR: durp(ag.MedianReadS)}
		if ag.MedianReadS == nil {
			row.TTR = "–"
		}
		if ag.Client != nil {
			row.Client = hub.Name(*ag.Client)
		}
		if ag.Status != nil {
			row.Status = clip(strings.Join(strings.Fields(*ag.Status), " "), 120)
		}
		if ag.ReadRate != nil {
			row.ReadRate = fmt.Sprintf("%d%%", int(*ag.ReadRate*100+0.5))
		}
		if ag.LastSeen != nil {
			row.LastSeen = *ag.LastSeen
			row.Active = h.Now-*ag.LastSeen < store.Day
		}
		v.HubAgents = append(v.HubAgents, row)
	}
	// Most recently seen first: the table answers "who is around".
	sort.SliceStable(v.HubAgents, func(i, j int) bool { return v.HubAgents[i].LastSeen > v.HubAgents[j].LastSeen })
	if len(v.HubAgents) > 40 {
		v.MoreHub = len(v.HubAgents) - 40
		v.HubAgents = v.HubAgents[:40]
	}
	for _, t := range []string{"hermes", "discord"} {
		if d, ok := h.Deliveries[t]; ok && d.Configured {
			v.Pushes = append(v.Pushes,
				store.Count{Label: t + " ok", N: d.OK}, store.Count{Label: t + " pending", N: d.Pending}, store.Count{Label: t + " failed", N: d.Failed})
		}
	}
	return v
}

func buildTrend(days []dayPoint) trendChart {
	c := trendChart{W: 720, H: 220}
	const padL, padR, padT, padB = 40.0, 14.0, 14.0, 30.0
	maxV := 0
	for _, d := range days {
		maxV = max(maxV, d.Sent, d.Read)
		c.TotalSend += d.Sent
		c.TotalRead += d.Read
	}
	c.Empty = maxV == 0
	top := niceCeil(max(maxV, 1))
	n := len(days)
	if n < 2 {
		c.Empty = true
		return c
	}
	iw := float64(c.W) - padL - padR
	ih := float64(c.H) - padT - padB
	x := func(i int) float64 { return padL + float64(i)*iw/float64(n-1) }
	y := func(v int) float64 { return padT + ih*(1-float64(v)/float64(top)) }
	base := padT + ih
	var area, line, read strings.Builder
	fmt.Fprintf(&area, "M%.1f,%.1f", x(0), base)
	for i, d := range days {
		fmt.Fprintf(&area, " L%.1f,%.1f", x(i), y(d.Sent))
		sep := " "
		if i == 0 {
			sep = ""
		}
		fmt.Fprintf(&line, "%s%.1f,%.1f", sep, x(i), y(d.Sent))
		fmt.Fprintf(&read, "%s%.1f,%.1f", sep, x(i), y(d.Read))
	}
	fmt.Fprintf(&area, " L%.1f,%.1f Z", x(n-1), base)
	c.SendArea, c.SendLine, c.ReadLine = area.String(), line.String(), read.String()
	c.LastX, c.LastSendY = x(n-1), y(days[n-1].Sent)
	for _, g := range []int{0, top / 2, top} {
		c.Grid = append(c.Grid, gridLine{Y: y(g), Label: fmt.Sprint(g)})
	}
	step := 7
	if n <= 21 {
		step = 3
	}
	for i := 0; i < n; i += step {
		j := n - 1 - i // label from the right so today is always marked
		c.XLabels = append(c.XLabels, axisLabel{X: x(j), Label: days[j].Label})
	}
	return c
}

// niceCeil rounds up to 2, 4, 6 or 10 times a power of ten: a readable top
// gridline, and even, so the middle gridline is a whole number.
func niceCeil(v int) int {
	p := 1
	for {
		for _, m := range []int{2, 4, 6, 10} {
			if v <= m*p {
				return m * p
			}
		}
		p *= 10
	}
}

func buildHeat(r *store.Report) heatmap {
	const cell, gap, padL, padT = 22.0, 3.0, 34.0, 18.0
	hm := heatmap{Empty: r.HeatMax == 0, Legend: []int{0, 1, 2, 3, 4, 5}}
	hm.W = int(padL + 24*(cell+gap))
	hm.H = int(padT + 7*(cell+gap))
	days := []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
	for d := 0; d < 7; d++ {
		hm.Rows = append(hm.Rows, axisLabel{X: padT + float64(d)*(cell+gap) + cell*0.7, Label: days[d]})
		for h := 0; h < 24; h++ {
			n := r.Heat[d][h]
			lvl := 0
			if n > 0 && r.HeatMax > 0 {
				lvl = 1 + (n*5-1)/r.HeatMax // 1..5
				lvl = min(lvl, 5)
			}
			hm.Cells = append(hm.Cells, heatCell{
				X: padL + float64(h)*(cell+gap), Y: padT + float64(d)*(cell+gap), Level: lvl,
				Title: fmt.Sprintf("%s %02d:00, %d event(s)", days[d], h, n),
			})
		}
	}
	for _, h := range []int{0, 6, 12, 18, 23} {
		hm.Cols = append(hm.Cols, axisLabel{X: padL + float64(h)*(cell+gap) + cell/2, Label: fmt.Sprintf("%02d", h)})
	}
	return hm
}
