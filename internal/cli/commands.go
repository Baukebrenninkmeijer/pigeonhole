package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/identity"
	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

func (a *App) join() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	if err := s.Join(w.Name, w.RepoKey, w.Top, a.session(), a.now()); err != nil {
		return fmt.Errorf("cannot create mailbox: %w", err)
	}
	fmt.Fprintln(a.Stdout, w.Name)
	a.register()
	return nil
}

// register makes this worktree known to the hub, best effort and within a
// second: the hub refuses mail to a name that has never called it. The
// session-start hook does the same through its unread check.
func (a *App) register() {
	c, err := a.hubClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
	defer cancel()
	_, err = c.Unread(ctx, a.as())
	a.debug(err)
}

func (a *App) peers() error {
	live, err := a.live()
	if err != nil {
		return err
	}
	me := a.me().Name
	for _, p := range live {
		if p.Name != me {
			fmt.Fprintln(a.Stdout, p.Name)
		}
	}
	return nil
}

func (a *App) live() ([]store.Agent, error) {
	s, err := a.db()
	if err != nil {
		return nil, err
	}
	return s.Live(a.now())
}

// boardLines ranks the roster: same repo before other repos, and within
// each, an agent with a status before a bare name. A bare sibling worktree
// outranks a statused stranger, because the sibling is the one you can
// collide with. Within a tier, the most recent join comes first. The
// session-start hook prints the first twelve of these and must not re-sort.
func (a *App) boardLines() ([]string, error) {
	live, err := a.live()
	if err != nil {
		return nil, err
	}
	w := a.me()
	var tiers [4][]string
	for _, p := range live {
		if p.Name == w.Name {
			continue
		}
		t := 2
		if w.Repo != "" && strings.HasPrefix(p.Name, w.Repo+"-") {
			t = 0
		}
		line := p.Name
		if p.Status != "" {
			line += ": " + p.Status
		} else {
			t++
		}
		tiers[t] = append(tiers[t], line)
	}
	var out []string
	for _, t := range tiers {
		out = append(out, t...)
	}
	return out, nil
}

func (a *App) board() error {
	lines, err := a.boardLines()
	if err != nil {
		return err
	}
	for _, l := range lines {
		fmt.Fprintln(a.Stdout, l)
	}
	return nil
}

func (a *App) status(args []string) error {
	text := strings.Join(args, " ")
	if len(args) == 0 {
		in, err := a.readStdin(64 * 1024)
		if err != nil {
			return err
		}
		text = in
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	if err := s.SetStatus(w.Name, w.RepoKey, w.Top, text, a.session(), a.now()); err != nil {
		return fmt.Errorf("write failed: %w", err)
	}
	// The hub's board is best effort: the local one is the one that matters
	// for collisions, and a hub that is down must not fail a status.
	a.postStatus(store.SanitizeStatus(text), cmdTimeout)
	return a.board()
}

func (a *App) rel(path string) (string, bool) {
	w := a.me()
	if !w.InGit {
		return "", false
	}
	return identity.RelPath(w.Top, a.Cwd, path)
}

func (a *App) touchCmd(args []string) error {
	if len(args) < 1 {
		return usageError("touch <path>")
	}
	rel, ok := a.rel(args[0])
	if !ok {
		return nil
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	return s.Touch(a.me().Name, a.me().RepoKey, rel, a.now(), a.session())
}

// touchedCmd prints "name<TAB>epoch<TAB>status" for each other agent who
// edited the file within the collision window, most recent first.
func (a *App) touchedCmd(args []string) error {
	if len(args) < 1 {
		return usageError("touched <path>")
	}
	rel, ok := a.rel(args[0])
	if !ok {
		return nil
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	hits, err := s.Touched(a.me().Name, a.me().RepoKey, rel, a.now()-store.CollideAge)
	if err != nil {
		return err
	}
	for _, h := range hits {
		fmt.Fprintf(a.Stdout, "%s\t%d\t%s\n", h.Peer, h.At, h.Status)
	}
	return nil
}

// claimPath resolves a claim target; a directory gets a trailing slash so it
// covers everything below it.
func (a *App) claimPath(arg string) (string, error) {
	if !a.me().InGit {
		return "", errors.New("claims are per repo; run this inside a git worktree")
	}
	rel, ok := a.rel(arg)
	if !ok {
		return "", fmt.Errorf("%s is not inside this worktree", arg)
	}
	p := arg
	if !filepath.IsAbs(p) {
		p = filepath.Join(a.Cwd, p)
	}
	// A trailing slash is a directory claim even when the directory does not
	// exist yet: claiming newdir/ before creating it is the common case.
	if fi, err := os.Stat(p); (err == nil && fi.IsDir()) || strings.HasSuffix(arg, "/") {
		rel += "/"
	}
	return rel, nil
}

func (a *App) claim(args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return usageError("claim <path> [hours]")
	}
	hours := 4.0
	if len(args) == 2 {
		h, err := strconv.ParseFloat(args[1], 64)
		if err != nil || h <= 0 || h > 24*7 {
			return fmt.Errorf("hours must be a number between 0 and 168, got %q", args[1])
		}
		hours = h
	}
	rel, err := a.claimPath(args[0])
	if err != nil {
		return err
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	now := a.now()
	expires := now + int64(hours*3600)
	err = s.AddClaim(w.Name, w.RepoKey, rel, expires, now)
	var ec *store.ErrClaimed
	if errors.As(err, &ec) {
		return fmt.Errorf("%s is claimed by %s (%s) until %s; ask them first: echo 'what you need' | pigeonhole send %s",
			rel, ec.Claim.Agent, ec.Claim.RelPath, clock(ec.Claim.ExpiresAt), ec.Claim.Agent)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "claimed %s until %s\n", rel, clock(expires))
	return nil
}

func (a *App) unclaim(args []string) error {
	if len(args) != 1 {
		return usageError("unclaim <path> | --all")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	w := a.me()
	rel := ""
	if args[0] != "--all" {
		if rel, err = a.claimPath(args[0]); err != nil {
			return err
		}
	}
	n, err := s.ReleaseClaim(w.Name, w.RepoKey, rel, a.now())
	if err != nil {
		return err
	}
	if n == 0 && rel != "" {
		return fmt.Errorf("you hold no claim on %s", rel)
	}
	fmt.Fprintf(a.Stdout, "released %d claim(s)\n", n)
	return nil
}

func (a *App) claims() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	cs, err := s.ActiveClaims(a.now())
	if err != nil {
		return err
	}
	now := a.now()
	for _, c := range cs {
		fmt.Fprintf(a.Stdout, "%-28s %-40s %-16s until %s (%s left)\n", c.Agent, c.RelPath, "("+repoName(c.RepoKey)+")", clock(c.ExpiresAt), hms(c.ExpiresAt-now))
	}
	return nil
}

func clock(t int64) string { return time.Unix(t, 0).Format("15:04") }

func (a *App) logCmd(args []string) error {
	if len(args) < 1 {
		return usageError("log <event> [arg]")
	}
	s, err := a.db()
	if err != nil {
		return err
	}
	arg := ""
	if len(args) > 1 {
		arg = strings.Join(args[1:], " ")
	}
	return s.Log(identity.Sanitize(args[0]), a.me().Name, a.session(), 0, arg, a.now())
}

func (a *App) sweep() error {
	s, err := a.db()
	if err != nil {
		return err
	}
	return s.Sweep(a.me().Name, a.now())
}
