package main

// fakeHub is an in-memory stand-in for the brain hub's REST API, close
// enough to its contract (projects/brain/brain/hub.py) that the binary
// cannot tell the difference: bearer auth, one receipt per recipient, room
// posts fanned out to every known agent but the sender, replies to the
// parent's sender, {"error": ...} bodies, the 100-message inbox cap.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const hubToken = "test-token-not-a-secret"

// tokenClients are always addressable, like the hub's active token clients;
// any other name only after it has made a hub call.
var tokenClients = map[string]bool{"hermes": true, "grokbot": true, "codex": true, "claude-code": true}

type fakeMsg struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	From      string `json:"from"`
	To        string `json:"to,omitempty"`
	Room      string `json:"room,omitempty"`
	ThreadID  int64  `json:"thread_id"`
	ParentID  int64  `json:"parent_id,omitempty"`
	Text      string `json:"text"`
	CreatedAt int64  `json:"created_at"`
	ClientID  string `json:"-"`
}

type fakeHub struct {
	*httptest.Server
	mu       sync.Mutex
	msgs     []*fakeMsg
	receipts map[string]map[int64]bool // agent -> message id -> read
	known    map[string]bool
	status   map[string]string
	hits     map[string]int // path -> request count
	delay    time.Duration  // applied to /unread
	down     bool           // every request answers 503
}

func newFakeHub(t *testing.T) *fakeHub {
	h := &fakeHub{receipts: map[string]map[int64]bool{}, known: map[string]bool{}, status: map[string]string{}, hits: map[string]int{}}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHub) set(fn func(h *fakeHub)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(h)
}

func (h *fakeHub) count(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hits[path]
}

// sent returns every stored message in id order.
func (h *fakeHub) sent() []fakeMsg {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]fakeMsg, len(h.msgs))
	for i, m := range h.msgs {
		out[i] = *m
	}
	return out
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	reply(w, code, map[string]string{"error": msg})
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.hits[r.URL.Path]++
	delay, down := h.delay, h.down
	h.mu.Unlock()
	if down {
		fail(w, 503, "down for maintenance")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+hubToken {
		fail(w, 401, "missing or invalid token")
		return
	}
	if r.URL.Path == "/hub/api/unread" && delay > 0 {
		time.Sleep(delay)
	}
	var body map[string]any
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			fail(w, 400, "body must be JSON")
			return
		}
	}
	str := func(k string) string {
		if v, ok := body[k].(string); ok {
			return v
		}
		return r.URL.Query().Get(k)
	}
	as := strings.ToLower(strings.TrimSpace(str("as")))
	if as == "" {
		as = "claude-code"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.known[as] = true
	now := time.Now().Unix()

	mine := func(m *fakeMsg) bool {
		_, got := h.receipts[as][m.ID]
		return m.From == as || got
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/hub/api/thread/"); ok {
		n, _ := strconv.Atoi(id)
		if n < 1 || n > len(h.msgs) || !mine(h.msgs[n-1]) {
			reply(w, 404, map[string]any{"error": "no such thread", "id": n})
			return
		}
		ms := []fakeMsg{}
		for _, m := range h.msgs {
			if m.ThreadID == h.msgs[n-1].ThreadID && mine(m) {
				ms = append(ms, *m)
			}
		}
		reply(w, 200, map[string]any{"messages": ms})
		return
	}
	switch r.URL.Path {
	case "/hub/api/search":
		q := strings.Fields(strings.ToLower(r.URL.Query().Get("q")))
		if len(q) == 0 {
			fail(w, 400, "q is empty")
			return
		}
		ms := []fakeMsg{}
		for i := len(h.msgs) - 1; i >= 0; i-- {
			m := h.msgs[i]
			hit := mine(m)
			for _, word := range q {
				hit = hit && strings.Contains(strings.ToLower(m.Text), word)
			}
			if hit {
				ms = append(ms, *m)
			}
		}
		reply(w, 200, map[string]any{"messages": ms})
	case "/hub/api/messages":
		kind, text := str("kind"), str("text")
		if strings.TrimSpace(text) == "" {
			fail(w, 400, "text is empty")
			return
		}
		m := &fakeMsg{ID: int64(len(h.msgs) + 1), Kind: kind, From: as, Text: text, CreatedAt: now, ClientID: str("client_id")}
		m.ThreadID = m.ID
		var to []string
		switch kind {
		case "post":
			if room := str("room"); room != "" && room != "all" {
				fail(w, 400, "only the room 'all' exists")
				return
			}
			m.Room = "all"
			for a := range h.known {
				if a != as {
					to = append(to, a)
				}
			}
		case "direct", "ask":
			m.To = strings.ToLower(str("to"))
			if m.To == "" {
				fail(w, 400, "to is required")
				return
			}
			if !h.known[m.To] && !tokenClients[m.To] {
				reply(w, 404, map[string]string{"error": "unknown agent", "agent": m.To})
				return
			}
			to = []string{m.To}
		case "reply":
			pid, _ := body["parent_id"].(float64)
			if int(pid) < 1 || int(pid) > len(h.msgs) {
				fail(w, 400, "no message with id "+strconv.Itoa(int(pid)))
				return
			}
			p := h.msgs[int(pid)-1]
			if p.From == as {
				fail(w, 400, "message is your own")
				return
			}
			m.ParentID, m.ThreadID, m.To = p.ID, p.ThreadID, p.From
			if _, ok := h.receipts[as][p.ID]; ok {
				h.receipts[as][p.ID] = true // replying shows the parent was read
			}
			to = []string{p.From}
		default:
			fail(w, 400, "unknown kind "+kind)
			return
		}
		h.msgs = append(h.msgs, m)
		for _, a := range to {
			if h.receipts[a] == nil {
				h.receipts[a] = map[int64]bool{}
			}
			h.receipts[a][m.ID] = false
		}
		reply(w, 200, map[string]any{"id": m.ID})
	case "/hub/api/inbox":
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit < 1 || limit > 100 {
			limit = 100
		}
		var ids []int64
		unread := 0
		for id, read := range h.receipts[as] {
			if !read {
				unread++
			}
			if q.Get("unread_only") != "0" && read {
				continue
			}
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		if len(ids) > limit {
			ids = ids[len(ids)-limit:]
		}
		ms := []fakeMsg{}
		for _, id := range ids {
			ms = append(ms, *h.msgs[id-1])
			if q.Get("mark_read") == "1" {
				h.receipts[as][id] = true
			}
		}
		reply(w, 200, map[string]any{"messages": ms, "unread": unread})
	case "/hub/api/unread":
		n, newest := 0, int64(0)
		from := map[string]bool{}
		for id, read := range h.receipts[as] {
			if !read {
				n++
				newest = max(newest, id)
				from[h.msgs[id-1].From] = true
			}
		}
		names := []string{}
		for f := range from {
			names = append(names, f)
		}
		sort.Strings(names)
		reply(w, 200, map[string]any{"unread": n, "newest_id": newest, "from": names})
	case "/hub/api/read":
		ids, _ := body["ids"].([]any)
		for _, v := range ids {
			id, _ := v.(float64)
			if _, ok := h.receipts[as][int64(id)]; ok {
				h.receipts[as][int64(id)] = true
			}
		}
		reply(w, 200, map[string]any{"ok": true})
	case "/hub/api/status":
		if len(str("text")) > 200 {
			fail(w, 400, "status is at most 200 characters")
			return
		}
		h.status[as] = str("text")
		reply(w, 200, map[string]any{"ok": true})
	case "/hub/api/agents":
		ags := []map[string]any{}
		for a := range h.known {
			ags = append(ags, map[string]any{"name": a, "client": "claude-code", "status": h.status[a], "last_seen": now})
		}
		reply(w, 200, map[string]any{"agents": ags})
	case "/hub/api/stats":
		unread := 0
		for _, rc := range h.receipts {
			for _, read := range rc {
				if !read {
					unread++
				}
			}
		}
		reply(w, 200, map[string]any{
			"days": 14, "now": now,
			"kpis":   map[string]any{"messages": len(h.msgs), "open_asks": 0, "unread": unread, "median_read_s": 90, "active_agents": len(h.known), "agents": len(h.known), "failed_deliveries": 0},
			"daily":  []map[string]any{{"day": time.Now().Format("2006-01-02"), "sent": len(h.msgs), "read": 0}},
			"agents": []map[string]any{{"name": "hermes", "client": "hermes", "sent": 1, "received": 2, "read": 2, "read_rate": 1.0, "median_read_s": 30, "unread": 0, "last_seen": now}},
			"funnel": map[string]any{"sent": len(h.msgs), "delivered": len(h.msgs), "read": 0, "replied": 0},
			"aging":  map[string]any{"<1h": unread}, "deliveries": map[string]any{},
		})
	default:
		fail(w, 404, "not found")
	}
}
