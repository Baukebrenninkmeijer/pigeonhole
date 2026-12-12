// Package identity derives an agent's mailbox name and repo key from the git
// worktree it runs in, byte for byte the way the shell version did, so that
// mailboxes created by the shell version keep their names after migration.
//
// Identity is a property of the WORKTREE, not of the shell's cwd: deriving the
// workspace half from $PWD made `cd docs && whoami` answer <repo>-docs and
// silently forked one agent into a second mailbox nobody read.
package identity

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Repo is what git says about the worktree containing a directory.
type Repo struct {
	CommonDir string // absolute, symlinks resolved: what `git rev-parse --path-format=absolute --git-common-dir` prints
	Top       string // absolute, symlinks resolved: what `git rev-parse --show-toplevel` prints
}

// ErrNotGit means the directory is not inside a git worktree.
var ErrNotGit = errors.New("not in a git worktree")

// Discover finds the worktree containing cwd. It reads .git, gitdir: and
// commondir itself rather than running git, because it sits on the hook hot
// path and forking git costs more than everything else the hook does. Any
// layout it does not fully understand (GIT_DIR in the environment, a bare
// repo, a cwd inside .git) falls back to asking git, so it is never wrong,
// only occasionally slower.
func Discover(cwd string) (Repo, error) {
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"} {
		if os.Getenv(k) != "" {
			return discoverWithGit(cwd)
		}
	}
	r, ok := discoverFS(cwd)
	if ok {
		return r, nil
	}
	return discoverWithGit(cwd)
}

func discoverFS(cwd string) (Repo, bool) {
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return Repo{}, false
	}
	if !filepath.IsAbs(dir) {
		return Repo{}, false
	}
	// Inside a .git directory git has no toplevel; let git decide.
	if base := filepath.Base(dir); base == ".git" || strings.Contains(dir, string(filepath.Separator)+".git"+string(filepath.Separator)) {
		return Repo{}, false
	}
	for {
		dotgit := filepath.Join(dir, ".git")
		fi, err := os.Lstat(dotgit)
		if err == nil {
			gitdir := ""
			switch {
			case fi.IsDir():
				gitdir = dotgit
			case fi.Mode().IsRegular():
				b, err := os.ReadFile(dotgit)
				if err != nil {
					return Repo{}, false
				}
				line := strings.TrimSpace(string(b))
				if !strings.HasPrefix(line, "gitdir:") {
					return Repo{}, false
				}
				gitdir = strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
				if !filepath.IsAbs(gitdir) {
					gitdir = filepath.Join(dir, gitdir)
				}
			default:
				return Repo{}, false
			}
			if _, err := os.Stat(filepath.Join(gitdir, "HEAD")); err != nil {
				return Repo{}, false
			}
			common := gitdir
			if b, err := os.ReadFile(filepath.Join(gitdir, "commondir")); err == nil {
				c := strings.TrimSpace(string(b))
				if !filepath.IsAbs(c) {
					c = filepath.Join(gitdir, c)
				}
				common = c
			}
			common, err = filepath.EvalSymlinks(common)
			if err != nil {
				return Repo{}, false
			}
			return Repo{CommonDir: common, Top: dir}, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Repo{}, false
		}
		dir = parent
	}
}

func discoverWithGit(cwd string) (Repo, error) {
	cmd := exec.Command("git", "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-toplevel")
	cmd.Dir = cwd
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return Repo{}, ErrNotGit
	}
	sc := bufio.NewScanner(&out)
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	// A bare repo prints a common dir and no toplevel: not a worktree.
	if len(lines) < 2 || lines[0] == "" || lines[1] == "" {
		return Repo{}, ErrNotGit
	}
	return Repo{CommonDir: lines[0], Top: lines[1]}, nil
}

// Sanitize folds a name to the set that is safe as a path component and as a
// JSON string: anything outside [A-Za-z0-9._-] becomes '-', byte by byte as
// `tr` did, so a multibyte character becomes several dashes exactly as before.
func Sanitize(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			b[i] = '-'
		}
	}
	n := string(b)
	switch {
	case n == "" || n == "." || n == "..":
		return "unnamed"
	case strings.HasPrefix(n, "."):
		return "agent" + n
	}
	return n
}

// Who is the identity of the agent running in a directory.
type Who struct {
	Name    string // mailbox name, <repo>-<workspace>
	Repo    string // the repo half; empty outside git
	RepoKey string // <cksum of common dir>-<repo>; empty outside git
	Top     string // worktree root; empty outside git
	InGit   bool
}

// Whoami resolves the agent identity for cwd. pwd is the logical working
// directory ($PWD), used for the name outside a git repo, as the shell did.
func Whoami(cwd, pwd string) Who {
	r, err := Discover(cwd)
	if err != nil {
		if pwd == "" {
			pwd = cwd
		}
		return Who{Name: Sanitize(filepath.Base(pwd))}
	}
	repo := Sanitize(filepath.Base(filepath.Dir(r.CommonDir)))
	return Who{
		Name:    Sanitize(filepath.Base(filepath.Dir(r.CommonDir)) + "-" + filepath.Base(r.Top)),
		Repo:    repo,
		RepoKey: fmt.Sprintf("%d-%s", Cksum([]byte(r.CommonDir)), repo),
		Top:     r.Top,
		InGit:   true,
	}
}

// RelPath expresses path relative to the worktree root top, with symlinks
// resolved on both sides so /tmp and /private/tmp on macOS cannot split one
// file into two. Unlike the shell version a file in a directory that does not
// exist yet is still resolved, through its nearest existing ancestor. ok is
// false when the path is outside the worktree.
func RelPath(top, cwd, path string) (string, bool) {
	if top == "" || path == "" {
		return "", false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	abs := resolveExisting(filepath.Clean(path))
	rtop, err := filepath.EvalSymlinks(top)
	if err != nil {
		rtop = top
	}
	rel, err := filepath.Rel(rtop, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// resolveExisting resolves symlinks in the longest existing prefix of p and
// appends the rest unchanged.
func resolveExisting(p string) string {
	var rest []string
	cur := p
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{r}, rest...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

// Cksum is POSIX cksum(1): CRC-32 with polynomial 0x04C11DB7, MSB first, over
// the data followed by its length, complemented. The shell version keyed repos
// on `cksum` of the common dir, and migrated .touched lines carry that key.
func Cksum(data []byte) uint32 {
	var crc uint32
	step := func(b byte) {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	for _, b := range data {
		step(b)
	}
	for n := len(data); n > 0; n >>= 8 {
		step(byte(n))
	}
	return ^crc
}
