package identity

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"api-dubai":   "api-dubai",
		"a b/c":       "a-b-c",
		"":            "unnamed",
		".":           "unnamed",
		"..":          "unnamed",
		".hidden":     "agent.hidden",
		"café":        "caf--", // two bytes, two dashes, as tr did
		"x\"y\\z\nq":  "x-y-z-q",
		"billing_v2.": "billing_v2.",
	}
	for in, want := range cases {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCksumMatchesPOSIX(t *testing.T) {
	// Values from `printf '%s' X | cksum` on macOS and GNU coreutils.
	cases := map[string]uint32{
		"":          4294967295,
		"/a/b/.git": 666205243,
	}
	for in, want := range cases {
		if got := Cksum([]byte(in)); got != want {
			t.Errorf("Cksum(%q) = %d, want %d", in, got, want)
		}
	}
	if path, err := exec.LookPath("cksum"); err == nil {
		for _, in := range []string{"hello", "/private/tmp/x/alpha/.git", strings.Repeat("y", 300)} {
			cmd := exec.Command(path)
			cmd.Stdin = strings.NewReader(in)
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			want := strings.Fields(string(out))[0]
			if got := Cksum([]byte(in)); want != itoa(got) {
				t.Errorf("Cksum(%q) = %d, system cksum %s", in, got, want)
			}
		}
	}
}

func itoa(n uint32) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// The filesystem discovery must agree with git itself on every layout the
// shell version ran in, or a mailbox name changes under an agent.
func TestDiscoverAgreesWithGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	alpha := filepath.Join(tmp, "alpha")
	os.MkdirAll(filepath.Join(alpha, "docs", "deep"), 0o755)
	git(t, alpha, "init", "-q", ".")
	git(t, alpha, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, alpha, "worktree", "add", "-q", filepath.Join(tmp, "wt"))
	os.MkdirAll(filepath.Join(tmp, "wt", "src"), 0o755)
	os.Symlink(alpha, filepath.Join(tmp, "link"))

	for _, d := range []string{"alpha", "alpha/docs/deep", "wt", "wt/src", "link", "link/docs"} {
		dir := filepath.Join(tmp, d)
		got, ok := discoverFS(dir)
		if !ok {
			t.Fatalf("%s: discoverFS failed", d)
		}
		want, err := discoverWithGit(dir)
		if err != nil {
			t.Fatalf("%s: %v", d, err)
		}
		if got != want {
			t.Errorf("%s: discoverFS = %+v, git = %+v", d, got, want)
		}
	}

	if w := Whoami(filepath.Join(tmp, "alpha", "docs"), ""); w.Name != "alpha-alpha" {
		t.Errorf("whoami in subdir = %q, want alpha-alpha", w.Name)
	}
	if w := Whoami(filepath.Join(tmp, "wt", "src"), ""); w.Name != "alpha-wt" || w.Repo != "alpha" {
		t.Errorf("whoami in worktree = %+v", w)
	}
	a, b := Whoami(alpha, ""), Whoami(filepath.Join(tmp, "wt"), "")
	if a.RepoKey == "" || a.RepoKey != b.RepoKey {
		t.Errorf("worktrees of one repo must share a repo key: %q vs %q", a.RepoKey, b.RepoKey)
	}

	plain := filepath.Join(tmp, "plain dir")
	os.MkdirAll(plain, 0o755)
	if w := Whoami(plain, plain); w.InGit || w.Name != "plain-dir" {
		t.Errorf("outside git = %+v", w)
	}
}

func TestRelPath(t *testing.T) {
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	top := filepath.Join(tmp, "repo")
	os.MkdirAll(filepath.Join(top, "src"), 0o755)
	os.Symlink(top, filepath.Join(tmp, "alias"))

	cases := []struct {
		path, want string
		ok         bool
	}{
		{filepath.Join(top, "src", "app.py"), "src/app.py", true},
		{filepath.Join(tmp, "alias", "src", "app.py"), "src/app.py", true},
		{filepath.Join(top, "new", "dir", "x.go"), "new/dir/x.go", true},
		{"src/app.py", "src/app.py", true}, // relative to cwd=top
		{filepath.Join(tmp, "elsewhere.py"), "", false},
		{top, "", false},
	}
	for _, c := range cases {
		got, ok := RelPath(top, top, c.path)
		if got != c.want || ok != c.ok {
			t.Errorf("RelPath(%q) = %q,%v want %q,%v", c.path, got, ok, c.want, c.ok)
		}
	}
}
