package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/store"
)

const guardMarker = "# pigeonhole guard"

// GuardClaimedExit is the exit status of `guard check` when a staged file is
// claimed. It is a code of its own so that the generated hook can tell "a
// peer holds this file" from every way pigeonhole itself can go wrong.
const GuardClaimedExit = 3

// guardScript is the pre-commit hook. It fails open: it refuses a commit only
// when `guard check` says, with its dedicated exit code, that a file is
// claimed. A missing binary, a crash, a failed build and any other status all
// let the commit through. The launcher never builds for `guard check`.
const guardScript = `#!/bin/sh
` + guardMarker + ` (installed by 'pigeonhole guard install'; remove with 'pigeonhole guard uninstall')
# Refuses a commit that touches a file another worktree has claimed.
# Override for one commit with: git commit --no-verify
PG="$HOME/.pigeonhole/bin/pigeonhole"
[ -x "$PG" ] || exit 0
"$PG" guard check
[ $? -eq 3 ] && exit 1
exit 0
`

func (a *App) guard(args []string) error {
	if len(args) != 1 {
		return usageError("guard install|uninstall|check")
	}
	switch args[0] {
	case "install":
		return a.guardInstall()
	case "uninstall":
		return a.guardUninstall()
	case "check":
		return a.guardCheck()
	}
	return usageError("guard install|uninstall|check")
}

func (a *App) git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = a.Cwd
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// hookFile is the pre-commit path git will actually run. --git-path honours
// core.hooksPath, and the hooks directory is shared by every worktree of the
// repo, so one install guards all of them.
func (a *App) hookFile() (string, error) {
	if !a.me().InGit {
		return "", errors.New("not in a git worktree")
	}
	p, err := a.git("rev-parse", "--git-path", "hooks/pre-commit")
	if err != nil {
		return "", err
	}
	p = strings.TrimSpace(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(a.Cwd, p)
	}
	return p, nil
}

func (a *App) guardInstall() error {
	path, err := a.hookFile()
	if err != nil {
		return err
	}
	if b, err := os.ReadFile(path); err == nil && !bytes.Contains(b, []byte(guardMarker)) {
		return fmt.Errorf("%s already exists and is not pigeonhole's; add these lines to it instead:\n  \"$HOME/.pigeonhole/bin/pigeonhole\" guard check\n  [ $? -eq 3 ] && exit 1", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(guardScript), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o755); err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "installed %s\ncommits in every worktree of this repo now refuse files another worktree has claimed (override: git commit --no-verify)\n", path)
	return nil
}

func (a *App) guardUninstall() error {
	path, err := a.hookFile()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(a.Stdout, "no guard installed")
		return nil
	}
	if err != nil {
		return err
	}
	if !bytes.Contains(b, []byte(guardMarker)) {
		return fmt.Errorf("%s is not pigeonhole's; leaving it alone", path)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "removed %s\n", path)
	return nil
}

// guardCheck is the pre-commit hook body. It refuses (GuardClaimedExit) only
// when a staged file is covered by a live claim held by another agent in this
// repo. Every other failure, a panic included, lets the commit through: a
// pigeonhole bug must never stop someone committing.
func (a *App) guardCheck() (err error) {
	defer func() {
		if r := recover(); r != nil {
			if a.Getenv("PIGEONHOLE_DEBUG") != "" {
				fmt.Fprintf(a.Stderr, "pigeonhole guard panic: %v\n", r)
			}
			err = nil
		}
	}()
	w := a.me()
	if !w.InGit {
		return nil
	}
	s, err := store.OpenExisting(a.Home)
	if err != nil {
		return nil
	}
	a.store = s
	out, err := a.git("diff", "--cached", "--name-only", "-z", "--no-renames")
	if err != nil {
		return nil
	}
	now := a.now()
	type hit struct {
		file, agent, claim, status string
		until                      int64
	}
	var hits []hit
	for _, f := range strings.Split(out, "\x00") {
		if f == "" {
			continue
		}
		cs, err := s.ClaimsAgainst(w.Name, w.RepoKey, f, now)
		if err != nil {
			return nil
		}
		for _, c := range cs {
			h := hit{file: f, agent: c.Agent, claim: c.RelPath, until: c.ExpiresAt}
			if ag, _ := s.Agent(c.Agent); ag != nil {
				h.status = ag.Status
			}
			hits = append(hits, h)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	fmt.Fprintln(a.Stderr, "pigeonhole: this commit touches files another worktree has claimed:")
	seen := map[string]bool{}
	for _, h := range hits {
		line := fmt.Sprintf("  %s  claimed by %s", h.file, h.agent)
		if h.claim != h.file {
			line += " (via " + h.claim + ")"
		}
		line += " until " + clock(h.until)
		if h.status != "" {
			line += "  working on: " + h.status
		}
		fmt.Fprintln(a.Stderr, line)
		if !seen[h.agent] {
			seen[h.agent] = true
			s.Log("guard-block", w.Name, a.session(), 0, h.agent, now)
		}
	}
	fmt.Fprintf(a.Stderr, "Talk to them first: echo 'what you are committing' | \"$HOME/.pigeonhole/bin/pigeonhole\" send %s\n", hits[0].agent)
	fmt.Fprintln(a.Stderr, "To commit anyway: git commit --no-verify")
	return exitCode(GuardClaimedExit)
}
