// Package hub is pigeonhole's client for the agent hub: the REST API that
// holds every message. Mail lives only there; this package knows the
// endpoints, the bearer token and how to tell "the hub said no" from "the hub
// is not there", which is the difference between an error and a queued send.
package hub

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// DefaultURL is the hub on the tailnet.
const DefaultURL = "https://brain.boreal-triceratops.ts.net"

// FileName is the config file under ~/.pigeonhole.
const FileName = "hub.env"

// Config is where the hub is and how to authenticate. Token is a secret:
// nothing in pigeonhole ever prints it.
type Config struct {
	URL   string
	Token string
	// Source says where the token came from: "env", the file path, or "".
	Source string
}

// Configured reports whether there is a token to send.
func (c Config) Configured() bool { return c.Token != "" }

// Path is $HOME/.pigeonhole/hub.env.
func Path(home string) string { return filepath.Join(home, ".pigeonhole", FileName) }

// Load reads hub.env and lets PIGEONHOLE_HUB_URL and PIGEONHOLE_HUB_TOKEN
// override it, each on its own. A missing file is not an error.
func Load(home string, getenv func(string) string) Config {
	c := Config{URL: DefaultURL}
	p := Path(home)
	if f, err := os.Open(p); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
			if !ok || strings.HasPrefix(k, "#") {
				continue
			}
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch strings.TrimSpace(k) {
			case "PIGEONHOLE_HUB_URL":
				if v != "" {
					c.URL = v
				}
			case "PIGEONHOLE_HUB_TOKEN":
				if v != "" {
					c.Token, c.Source = v, p
				}
			}
		}
		f.Close()
	}
	if v := getenv("PIGEONHOLE_HUB_URL"); v != "" {
		c.URL = v
	}
	if v := getenv("PIGEONHOLE_HUB_TOKEN"); v != "" {
		c.Token, c.Source = v, "env"
	}
	c.URL = strings.TrimRight(c.URL, "/")
	return c
}

// ValidURL checks that a hub URL is an absolute http(s) URL without a query.
func ValidURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("not an http(s) URL: %q", raw)
	}
	return nil
}

// Save writes hub.env with mode 0600, atomically: a temp file created 0600
// from the start (never world-readable, not even for a moment), then renamed
// over the old one.
func Save(home, rawURL, token string) (string, error) {
	if err := ValidURL(rawURL); err != nil {
		return "", err
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t\r\n\"'") {
		return "", errors.New("the token must be one word with no quotes")
	}
	p := Path(home)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".hub.env.*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op after the rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return "", err
	}
	body := fmt.Sprintf("# written by 'pigeonhole hub login'; environment variables of the same name override\nPIGEONHOLE_HUB_URL=%s\nPIGEONHOLE_HUB_TOKEN=%s\n",
		strings.TrimRight(rawURL, "/"), token)
	if _, err := f.WriteString(body); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}
