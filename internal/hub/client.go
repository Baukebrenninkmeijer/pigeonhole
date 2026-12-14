package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxText is the hub's limit on a message's text.
const MaxText = 20 * 1024

// ErrNotConfigured means there is no hub URL or no token: run `pigeonhole hub login`.
var ErrNotConfigured = errors.New("hub not configured; run: pigeonhole hub login <url> <token>")

// Unreachable wraps a failure that says nothing about the request itself:
// no connection, a timeout, or a 5xx from the hub or a proxy in front of it.
// A send that fails this way is queued; anything else is the caller's error.
type Unreachable struct{ Err error }

func (u *Unreachable) Error() string { return "hub unreachable: " + u.Err.Error() }
func (u *Unreachable) Unwrap() error { return u.Err }

// IsUnreachable reports whether err means "try again later".
func IsUnreachable(err error) bool {
	var u *Unreachable
	return errors.As(err, &u)
}

// APIError is the hub refusing a request: a 4xx with its message.
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return "hub rejected the token (401); run: pigeonhole hub login <url> <token>"
	case http.StatusForbidden:
		return "hub refused this client (403): " + e.Msg
	}
	return fmt.Sprintf("hub refused the request (%d): %s", e.Status, e.Msg)
}

// Client talks to one hub.
type Client struct {
	cfg  Config
	http *http.Client
}

// New returns a client, or ErrNotConfigured without a URL and a token.
func New(cfg Config) (*Client, error) {
	if !cfg.Configured() {
		return nil, ErrNotConfigured
	}
	// No client-wide timeout: every call carries its own deadline, which is
	// how hooks get their one second.
	return &Client{cfg: cfg, http: &http.Client{}}, nil
}

// URL is the hub's base URL.
func (c *Client) URL() string { return c.cfg.URL }

// Name folds a pigeonhole name to the hub's alphabet: lowercase
// [a-z0-9._-], at most 64 bytes. Worktree names are already [A-Za-z0-9._-].
func Name(s string) string {
	b := []byte(strings.ToLower(s))
	for i, ch := range b {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '_' || ch == '-') {
			b[i] = '-'
		}
	}
	if len(b) > 64 {
		b = b[:64]
	}
	return string(b)
}

// Message is one hub message as the inbox returns it. Text is untrusted peer
// input and must never reach hook output.
type Message struct {
	ID        int64  `json:"id"`
	Kind      string `json:"kind"`
	From      string `json:"from"`
	To        string `json:"to,omitempty"`
	Room      string `json:"room,omitempty"`
	ThreadID  int64  `json:"thread_id"`
	ParentID  int64  `json:"parent_id,omitempty"`
	Text      string `json:"text"`
	CreatedAt Time   `json:"created_at"`
}

// Time accepts epoch seconds (integer or fractional) or an RFC 3339 string,
// so the client does not break on either encoding.
type Time int64

func (t *Time) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		*t = 0
		return nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		if f > 1e12 { // milliseconds
			f /= 1000
		}
		*t = Time(f)
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if v, err := time.Parse(layout, s); err == nil {
			*t = Time(v.Unix())
			return nil
		}
	}
	return fmt.Errorf("unrecognised time %q", s)
}

// Outgoing is a POST /hub/api/messages body. ClientID makes a resend of the
// same queued message recognisable to the hub.
type Outgoing struct {
	Kind     string `json:"kind"`
	To       string `json:"to,omitempty"`
	Room     string `json:"room,omitempty"`
	ParentID int64  `json:"parent_id,omitempty"`
	Text     string `json:"text"`
	As       string `json:"as,omitempty"`
	ClientID string `json:"client_id,omitempty"`
}

// Inbox is GET /hub/api/inbox.
type Inbox struct {
	Messages []Message `json:"messages"`
	Unread   int       `json:"unread"`
}

// Unread is GET /hub/api/unread: counts and names, never text.
type Unread struct {
	Unread   int      `json:"unread"`
	NewestID int64    `json:"newest_id"`
	From     []string `json:"from"`
}

// Agent is one row of GET /hub/api/agents.
type Agent struct {
	Name     string  `json:"name"`
	Client   string  `json:"client"`
	Status   *string `json:"status"`
	LastSeen Time    `json:"last_seen"`
}

// Send posts a message and returns its id.
func (c *Client) Send(ctx context.Context, m Outgoing) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, "/hub/api/messages", nil, m, &out); err != nil {
		return 0, err
	}
	if out.ID <= 0 {
		return 0, &APIError{Status: 200, Msg: "response carried no message id"}
	}
	return out.ID, nil
}

// Inbox lists messages for `as`.
func (c *Client) Inbox(ctx context.Context, as string, unreadOnly bool, limit int, markRead bool) (*Inbox, error) {
	q := url.Values{"as": {as}, "unread_only": {b01(unreadOnly)}, "limit": {strconv.Itoa(limit)}, "mark_read": {b01(markRead)}}
	var out Inbox
	if err := c.do(ctx, http.MethodGet, "/hub/api/inbox", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Unread is the cheap check the hooks make.
func (c *Client) Unread(ctx context.Context, as string) (*Unread, error) {
	var out Unread
	if err := c.do(ctx, http.MethodGet, "/hub/api/unread", url.Values{"as": {as}}, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MarkRead marks messages read for `as`.
func (c *Client) MarkRead(ctx context.Context, as string, ids []int64) error {
	return c.do(ctx, http.MethodPost, "/hub/api/read", nil, map[string]any{"ids": ids, "as": as}, nil)
}

// Status sets the status line of `as`.
func (c *Client) Status(ctx context.Context, as, text string) error {
	return c.do(ctx, http.MethodPost, "/hub/api/status", nil, map[string]any{"text": text, "as": as}, nil)
}

// Thread returns every message in the thread of id that as sent or
// received, oldest first. A thread as has no message in is a 404.
func (c *Client) Thread(ctx context.Context, as string, id int64) ([]Message, error) {
	var out struct {
		Messages []Message `json:"messages"`
	}
	if err := c.do(ctx, http.MethodGet, "/hub/api/thread/"+strconv.FormatInt(id, 10), url.Values{"as": {as}}, nil, &out); err != nil {
		return nil, err
	}
	return out.Messages, nil
}

// Search returns messages as sent or received that match every word of q,
// newest first. q is at most 200 characters.
func (c *Client) Search(ctx context.Context, as, q string, limit int) ([]Message, error) {
	var out struct {
		Messages []Message `json:"messages"`
	}
	if err := c.do(ctx, http.MethodGet, "/hub/api/search", url.Values{"as": {as}, "q": {q}, "limit": {strconv.Itoa(limit)}}, nil, &out); err != nil {
		return nil, err
	}
	return out.Messages, nil
}

// Agents lists every agent the hub knows.
func (c *Client) Agents(ctx context.Context) ([]Agent, error) {
	var out struct {
		Agents []Agent `json:"agents"`
	}
	if err := c.do(ctx, http.MethodGet, "/hub/api/agents", nil, nil, &out); err != nil {
		return nil, err
	}
	return out.Agents, nil
}

// Stats is GET /hub/api/stats: the hub dashboard's numbers, no text.
// Optional numbers are pointers, nil when the hub has no sample.
type Stats struct {
	Days int   `json:"days"`
	Now  int64 `json:"now"`
	KPIs struct {
		Messages         int    `json:"messages"`
		OpenAsks         int    `json:"open_asks"`
		Unread           int    `json:"unread"`
		MedianReadS      *int64 `json:"median_read_s"`
		ActiveAgents     int    `json:"active_agents"`
		Agents           int    `json:"agents"`
		FailedDeliveries int    `json:"failed_deliveries"`
	} `json:"kpis"`
	Daily []struct {
		Day  string `json:"day"` // YYYY-MM-DD in the hub's time zone
		Sent int    `json:"sent"`
		Read int    `json:"read"`
	} `json:"daily"`
	Agents []StatsAgent `json:"agents"`
	Funnel struct {
		Sent      int `json:"sent"`
		Delivered int `json:"delivered"`
		Read      int `json:"read"`
		Replied   int `json:"replied"`
	} `json:"funnel"`
	Aging      map[string]int      `json:"aging"`
	Deliveries map[string]Delivery `json:"deliveries"`
}

// AgingBuckets is the order of Stats.Aging's keys, youngest first.
var AgingBuckets = []string{"<1h", "1-6h", "6-24h", "1-3d", ">3d"}

// StatsAgent is one agent's row in Stats.
type StatsAgent struct {
	Name        string   `json:"name"`
	Client      *string  `json:"client"`
	Status      *string  `json:"status"`
	LastSeen    *int64   `json:"last_seen"`
	Sent        int      `json:"sent"`
	Received    int      `json:"received"`
	Read        int      `json:"read"`
	ReadRate    *float64 `json:"read_rate"`
	MedianReadS *int64   `json:"median_read_s"`
	Unread      int      `json:"unread"`
}

// Delivery is one outbound push target (hermes, discord).
type Delivery struct {
	Configured bool   `json:"configured"`
	OK         int    `json:"ok"`
	Pending    int    `json:"pending"`
	Failed     int    `json:"failed"`
	LastOKAt   *int64 `json:"last_ok_at"`
}

// Stats fetches the hub's numbers for the last `days` days.
func (c *Client) Stats(ctx context.Context, days int) (*Stats, error) {
	var out Stats
	if err := c.do(ctx, http.MethodGet, "/hub/api/stats", url.Values{"days": {strconv.Itoa(days)}}, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func b01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	u := c.cfg.URL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pigeonhole")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Strip the URL error wrapper's query string (it can carry `as`)
		// but keep the cause; the token is in a header and never in here.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &Unreachable{Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return &Unreachable{Err: err}
	}
	if resp.StatusCode >= 500 {
		return &Unreachable{Err: fmt.Errorf("%s from %s", resp.Status, path)}
	}
	if resp.StatusCode >= 400 || resp.StatusCode < 200 {
		return &APIError{Status: resp.StatusCode, Msg: errorText(raw)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("hub sent a response pigeonhole cannot read (%s): %w", path, err)
	}
	return nil
}

// errorText pulls a message out of {"error": "..."} or FastAPI's
// {"detail": ...}, falling back to the raw body, flattened and cut short.
func errorText(raw []byte) string {
	var m map[string]any
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range []string{"error", "detail", "message"} {
			if v, ok := m[k]; ok {
				if s, ok := v.(string); ok {
					msg = s
				} else if b, err := json.Marshal(v); err == nil {
					msg = string(b)
				}
				break
			}
		}
		if a, ok := m["agent"].(string); ok && a != "" {
			msg += ": " + a // 404 unknown agent names who
		}
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 300 {
		msg = msg[:300]
	}
	if msg == "" {
		msg = "no details"
	}
	return msg
}
