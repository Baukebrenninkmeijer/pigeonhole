package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// claim newdir/ before newdir exists is a directory claim: it keeps the
// slash, covers files below it, and the pre-edit warning names it.
func TestClaimNonexistentDirectoryKeepsTrailingSlash(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	wt := filepath.Join(f.root, "wt")
	f.git(a, "worktree", "add", "-q", wt)
	f.out(a, "", "join")
	f.out(wt, "", "join")

	contains(t, "claim keeps the slash", f.out(wt, "", "claim", "newdir/"), "claimed newdir/ until")
	contains(t, "claims lists it as a directory", f.out(a, "", "claims"), "newdir/ ")
	r := f.run(a, "", "claim", "newdir/sub/file.go")
	if r.code == 0 || !strings.Contains(r.err, "claimed by alpha-wt") {
		t.Fatalf("a file under a claimed, not yet existing directory must conflict: %+v", r)
	}
	// Without the slash, a name that does not exist is a file claim.
	contains(t, "file claim", f.out(wt, "", "claim", "later.txt"), "claimed later.txt until")
	// Releasing takes the same spelling.
	contains(t, "unclaim newdir/", f.out(wt, "", "unclaim", "newdir/"), "released 1 claim")
}

// guard check says "claimed" with exit status 3, nothing else does.
func TestGuardCheckExitCodes(t *testing.T) {
	f := newFx(t)
	a := f.repo("alpha")
	wt := filepath.Join(f.root, "wt")
	f.git(a, "worktree", "add", "-q", wt)
	f.out(a, "", "join")
	f.out(wt, "", "join")
	f.out(wt, "", "claim", "shared.py")

	if r := f.run(a, "", "guard", "check"); r.code != 0 {
		t.Fatalf("nothing staged: exit %d", r.code)
	}
	os.WriteFile(filepath.Join(a, "shared.py"), []byte("x"), 0o644)
	f.git(a, "add", "shared.py")
	if r := f.run(a, "", "guard", "check"); r.code != 3 || !strings.Contains(r.err, "claimed by alpha-wt") {
		t.Fatalf("claimed file: exit %d, stderr %q", r.code, r.err)
	}
	// Outside a repo, or with no database, it lets the commit through.
	if r := f.run(f.root, "", "guard", "check"); r.code != 0 {
		t.Fatalf("outside git: exit %d", r.code)
	}
	if r := f.runEnv(a, "", []string{"HOME=" + t.TempDir()}, "guard", "check"); r.code != 0 {
		t.Fatalf("no database: exit %d", r.code)
	}
	// The generated hook exits 1 on 3 and 0 on anything else.
	hookPath := strings.TrimSpace(f.git(a, "rev-parse", "--git-path", "hooks/pre-commit"))
	f.out(a, "", "guard", "install")
	body, _ := os.ReadFile(filepath.Join(a, hookPath))
	if !strings.Contains(string(body), "-eq 3") || strings.Contains(string(body), "exec ") {
		t.Fatalf("hook script:\n%s", body)
	}
}
