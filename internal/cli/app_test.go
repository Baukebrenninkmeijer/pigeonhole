package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// $PWD names the mailbox outside git only when it is the directory the
// process is really in; a stale or inherited one is ignored.
func TestLogicalPWD(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	real := filepath.Join(root, "real")
	other := filepath.Join(root, "other")
	os.MkdirAll(real, 0o755)
	os.MkdirAll(other, 0o755)
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, pwd, cwd, want string
	}{
		{"same directory", real, real, real},
		{"logical path through a symlink", link, real, link},
		{"stale: a different directory", other, real, ""},
		{"stale: no longer exists", filepath.Join(root, "gone"), real, ""},
		{"unset", "", real, ""},
	}
	for _, c := range cases {
		if got := logicalPWD(c.pwd, c.cwd); got != c.want {
			t.Errorf("%s: logicalPWD(%q, %q) = %q, want %q", c.name, c.pwd, c.cwd, got, c.want)
		}
	}
}
