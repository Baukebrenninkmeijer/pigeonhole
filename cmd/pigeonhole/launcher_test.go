package main

// Tests of bin/pigeonhole, the POSIX sh launcher, in a throwaway plugin root
// with a throwaway HOME and a PATH of symlinks to the few tools it may use.
// The real network and the real Go toolchain are never involved: curl and go
// are stand-in scripts that log their calls.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/cli"
)

// pluginRoot builds <tmp>/plugin with bin/pigeonhole copied from the repo and
// a plugin.json of the given version.
func pluginRoot(t *testing.T, version string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "plugin")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join("..", "..", "bin", "pigeonhole"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "pigeonhole"), src, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("{\n  \"$schema\": \"https://example.invalid/schema.json\",\n  \"name\": \"pigeonhole\",\n  \"version\": %q,\n  \"description\": \"x\"\n}\n", version)
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// toolPath is a directory of symlinks to the system tools the launcher uses,
// plus any stand-ins given (name -> script body). Nothing else is on PATH, so
// a tool the launcher should not need is simply absent.
func toolPath(t *testing.T, fakes map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"cat", "mkdir", "ln", "rm", "mv", "date", "find", "head", "awk", "mktemp", "chmod",
		"uname", "readlink", "rmdir", "sleep", "sed", "grep", "tr", "sha256sum", "shasum", "openssl", "dirname", "basename", "cp", "touch", "git"} {
		if p, err := exec.LookPath(tool); err == nil {
			os.Symlink(p, filepath.Join(dir, tool))
		}
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type launch struct {
	root, home, path string
}

func (l launch) cmd(stdin string, args ...string) *exec.Cmd {
	cmd := exec.Command("/bin/sh", append([]string{filepath.Join(l.root, "bin", "pigeonhole")}, args...)...)
	cmd.Env = []string{"HOME=" + l.home, "PATH=" + l.path}
	cmd.Stdin = strings.NewReader(stdin)
	return cmd
}

func (l launch) run(t *testing.T, stdin string, args ...string) (out, errs string, code int) {
	t.Helper()
	cmd := l.cmd(stdin, args...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	case <-time.After(60 * time.Second):
		cmd.Process.Kill()
		t.Fatalf("launcher %v did not return", args)
	}
	return o.String(), e.String(), code
}

func newLaunch(t *testing.T, version string, fakes map[string]string) launch {
	t.Helper()
	return launch{root: pluginRoot(t, version), home: filepath.Join(t.TempDir(), "home"), path: toolPath(t, fakes)}
}

func (l launch) built(version string) string {
	return filepath.Join(l.root, "bin", ".build", "pigeonhole-"+version)
}

func (l launch) stamp(version string) string {
	return filepath.Join(l.root, "bin", ".build", "verified-"+version)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func platform(t *testing.T) string {
	t.Helper()
	arch := map[string]string{"arm64": "arm64", "amd64": "amd64"}[runtime.GOARCH]
	if arch == "" || (runtime.GOOS != "darwin" && runtime.GOOS != "linux") {
		t.Skipf("no release binary for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return runtime.GOOS + "-" + arch
}

// fakeInstalled writes a stand-in pigeonhole that answers `version` the way
// the real one does and otherwise says what it was asked.
func fakeInstalled(t *testing.T, path, version string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	body := fmt.Sprintf("#!/bin/sh\ncase $1 in version) echo 'pigeonhole %s' ;; *) echo \"ran $*\" ;; esac\n", version)
	os.Remove(path)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// touchLater makes a file newer than anything the launcher stamped before.
func touchLater(t *testing.T, path string) {
	t.Helper()
	later := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

// A binary remembered for this version runs with an empty PATH: the launcher
// is builtins only. When that binary changes underneath the stamp, or the
// plugin version changes, it is not trusted.
func TestLauncherHotPathForksNothing(t *testing.T) {
	l := newLaunch(t, "1.2.3", nil)
	os.MkdirAll(filepath.Dir(l.built("1.2.3")), 0o755)
	os.WriteFile(l.built("1.2.3"), []byte("#!/bin/sh\necho ran-$1-$PIGEONHOLE_LAUNCHER\n"), 0o755)
	os.WriteFile(l.stamp("1.2.3"), nil, 0o644)
	hot := l
	hot.path = t.TempDir() // nothing on it
	out, errs, code := hot.run(t, "", "arg")
	if code != 0 || !strings.HasPrefix(out, "ran-arg-"+filepath.Join(l.root, "bin", "pigeonhole")) {
		t.Fatalf("hot path: code %d out %q err %q", code, out, errs)
	}

	// The binary is replaced after it was stamped: checked again, not run.
	touchLater(t, l.built("1.2.3"))
	out, _, _ = l.run(t, "{}", "hook", "post-tool")
	if strings.Contains(out, "ran-") {
		t.Fatalf("a replaced binary ran without being checked: %q", out)
	}

	// The plugin updates to 1.2.4: the 1.2.3 binary must not run.
	os.Chtimes(l.built("1.2.3"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	manifest, _ := os.ReadFile(filepath.Join(l.root, "plugin.json"))
	os.WriteFile(filepath.Join(l.root, "plugin.json"), bytes.ReplaceAll(manifest, []byte("1.2.3"), []byte("1.2.4")), 0o644)
	out, _, code = l.run(t, "{}", "hook", "post-tool")
	if code != 0 || strings.Contains(out, "ran-") {
		t.Fatalf("a binary of the old version ran after the version changed: %q", out)
	}
}

func TestLauncherUsesInstalledBinaryOfThePluginVersion(t *testing.T) {
	l := newLaunch(t, "1.0.0", nil)
	installed := filepath.Join(l.home, ".local", "bin", "pigeonhole")
	fakeInstalled(t, installed, "1.0.0")

	out, errs, code := l.run(t, "", "send", "x")
	if code != 0 || strings.TrimSpace(out) != "ran send x" {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	if !exists(l.built("1.0.0")) || !exists(l.stamp("1.0.0")) {
		t.Fatal("the verified binary was not remembered")
	}
	// The next call is the hot path: nothing on PATH, still works.
	hot := l
	hot.path = t.TempDir()
	if out, _, code := hot.run(t, "", "again"); code != 0 || strings.TrimSpace(out) != "ran again" {
		t.Fatalf("remembered binary: code %d out %q", code, out)
	}

	// Reinstalling a different version over it: not run, and it says what to do.
	fakeInstalled(t, installed, "0.9.0")
	touchLater(t, installed)
	out, errs, code = l.run(t, "", "send", "x")
	if code == 0 || strings.Contains(out, "ran") || !strings.Contains(errs, "install.sh") {
		t.Fatalf("wrong version: code %d out %q err %q", code, out, errs)
	}
	out, _, code = l.run(t, "{}", "hook", "session-start")
	var msg struct {
		SystemMessage string `json:"systemMessage"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &msg) != nil {
		t.Fatalf("session-start: code %d out %q", code, out)
	}
	for _, want := range []string{"pigeonhole inactive", "install.sh", "PIGEONHOLE_VERSION=1.0.0"} {
		if !strings.Contains(msg.SystemMessage, want) {
			t.Errorf("message %q lacks %q", msg.SystemMessage, want)
		}
	}
	for _, ev := range []string{"prompt", "post-tool", "pre-tool", "stop", "session-end"} {
		if out, errs, code := l.run(t, "{}", "hook", ev); code != 0 || out != "" || errs != "" {
			t.Errorf("%s: code %d out %q err %q", ev, code, out, errs)
		}
	}
}

// pigeonhole found on PATH counts as installed, if it is the right version.
func TestLauncherFindsInstalledBinaryOnPath(t *testing.T) {
	l := newLaunch(t, "1.0.0", map[string]string{"pigeonhole": "case $1 in version) echo 'pigeonhole 1.0.0' ;; *) echo \"onpath $*\" ;; esac\n"})
	if out, _, code := l.run(t, "", "go"); code != 0 || strings.TrimSpace(out) != "onpath go" {
		t.Fatalf("code %d out %q", code, out)
	}
}

// ~/.local/bin/pigeonhole may be a symlink to the launcher itself; probing it
// must not recurse.
func TestLauncherIgnoresItselfAsInstalledBinary(t *testing.T) {
	l := newLaunch(t, "1.0.0", nil)
	link := filepath.Join(l.home, ".local", "bin", "pigeonhole")
	os.MkdirAll(filepath.Dir(link), 0o755)
	if err := os.Symlink(filepath.Join(l.root, "bin", "pigeonhole"), link); err != nil {
		t.Fatal(err)
	}
	out, _, code := l.run(t, "{}", "hook", "session-start")
	if code != 0 || !strings.Contains(out, "pigeonhole inactive") {
		t.Fatalf("code %d out %q", code, out)
	}
}

// With Go and no installed binary the hook builds in the background and says
// nothing; the next call runs the new binary.
func TestLauncherBuildsInTheBackgroundWhenGoIsThere(t *testing.T) {
	l := newLaunch(t, cli.Version, map[string]string{"go": fmt.Sprintf(`out=
while [ $# -gt 0 ]; do case $1 in -o) out=$2 ;; esac; shift; done
cp %q "$out"
`, binary)})
	os.MkdirAll(l.home, 0o755)
	os.WriteFile(filepath.Join(l.root, "go.mod"), []byte("module x\n"), 0o644)

	out, errs, code := l.run(t, "{}", "hook", "session-start")
	if code != 0 || out != "" || errs != "" {
		t.Fatalf("with Go present the hook must stay silent: code %d out %q err %q", code, out, errs)
	}
	waitFor(t, "the background build", func() bool {
		return exists(l.stamp(cli.Version)) && !exists(filepath.Join(l.root, "bin", ".build", "lock"))
	})
	if out, _, code := l.run(t, "", "version"); code != 0 || strings.TrimSpace(out) != "pigeonhole "+cli.Version {
		t.Fatalf("built binary: code %d out %q", code, out)
	}
}

func TestLauncherHookWithoutBinaryOrGoSaysSo(t *testing.T) {
	l := newLaunch(t, "1.0.0", nil)
	out, errs, code := l.run(t, "{}", "hook", "session-start")
	if code != 0 || errs != "" || !strings.Contains(out, `"systemMessage":"pigeonhole inactive`) || !strings.Contains(out, "no Go") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	if exists(filepath.Join(l.root, "bin", ".build")) {
		t.Error("nothing should be created when there is nothing to do")
	}
}

func TestLauncherBuildBackoff(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "go.log")
	l := newLaunch(t, "1.0.0", map[string]string{"go": fmt.Sprintf("echo build >> %q\necho boom >&2\nexit 1\n", logf)})
	os.MkdirAll(l.home, 0o755)
	os.WriteFile(filepath.Join(l.root, "go.mod"), []byte("module x\n"), 0o644)
	calls := func() int { b, _ := os.ReadFile(logf); return strings.Count(string(b), "build") }
	failed := filepath.Join(l.root, "bin", ".build", "failed")

	if _, _, code := l.run(t, "", "version"); code == 0 {
		t.Fatal("a failed build must fail the command")
	}
	if calls() != 1 || !exists(failed) {
		t.Fatalf("after the first failure: %d builds, marker %v", calls(), exists(failed))
	}
	if b, _ := os.ReadFile(failed); strings.Trim(string(b), "0123456789\n") != "" {
		t.Fatalf("marker is not a timestamp: %q", b)
	}
	// Hooks and commands inside the hour do not build again.
	l.run(t, "{}", "hook", "post-tool")
	l.run(t, "{}", "hook", "session-start")
	_, errs, code := l.run(t, "", "version")
	if calls() != 1 || code == 0 || !strings.Contains(errs, "failed") {
		t.Fatalf("inside the backoff: %d builds, code %d, stderr %q", calls(), code, errs)
	}

	// A changed .go file lifts it...
	src := filepath.Join(l.root, "cmd", "pigeonhole", "main.go")
	os.MkdirAll(filepath.Dir(src), 0o755)
	os.WriteFile(src, []byte("package main\n"), 0o644)
	later := time.Now().Add(5 * time.Second)
	os.Chtimes(src, later, later)
	l.run(t, "", "version")
	if calls() != 2 {
		t.Fatalf("a newer .go file did not lift the backoff: %d builds", calls())
	}
	// ...and so does the hour passing.
	os.WriteFile(failed, []byte(fmt.Sprint(time.Now().Unix()-4000)+"\n"), 0o644)
	os.Chtimes(src, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	l.run(t, "", "version")
	if calls() != 3 {
		t.Fatalf("an old marker did not lift the backoff: %d builds", calls())
	}
}

// The pre-commit hook goes through the launcher with no binary, and a Go
// toolchain on PATH: it must pass at once, build nothing and create nothing.
func TestGuardThroughLauncherWithoutBinaryFailsOpen(t *testing.T) {
	f := newFx(t)
	repo := f.repo("alpha")
	goLog := filepath.Join(t.TempDir(), "go.log")
	l := launch{root: pluginRoot(t, cli.Version), home: f.home, path: toolPath(t, map[string]string{"go": fmt.Sprintf("echo build >> %q\nexit 1\n", goLog)})}
	os.WriteFile(filepath.Join(l.root, "go.mod"), []byte("module x\n"), 0o644)

	// Install the guard with the real binary, then point the stable link at a
	// launcher that has no binary behind it.
	f.out(repo, "", "join")
	f.out(repo, "", "guard", "install")
	link := filepath.Join(f.home, ".pigeonhole", "bin", "pigeonhole")
	os.MkdirAll(filepath.Dir(link), 0o755)
	os.Remove(link)
	if err := os.Symlink(filepath.Join(l.root, "bin", "pigeonhole"), link); err != nil {
		t.Fatal(err)
	}

	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("x"), 0o644)
	f.git(repo, "add", "a.txt")
	cmd := exec.Command("git", "commit", "-q", "-m", "with a dead guard")
	cmd.Dir = repo
	cmd.Env = append(append([]string{}, f.env...), "PATH="+l.path+":/usr/bin:/bin")
	start := time.Now()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the guard blocked a commit with no binary: %v\n%s", err, out)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("commit took %s", time.Since(start))
	}
	if exists(goLog) || exists(filepath.Join(l.root, "bin", ".build", "build.log")) || exists(filepath.Join(l.root, "bin", ".build", "lock")) {
		t.Fatal("the guard started a build")
	}

	// With the installed binary behind the launcher, the same hook blocks a
	// claimed file, and only that.
	os.MkdirAll(filepath.Join(f.home, ".local", "bin"), 0o755)
	data, _ := os.ReadFile(binary)
	os.WriteFile(filepath.Join(f.home, ".local", "bin", "pigeonhole"), data, 0o755)
	wt := filepath.Join(f.root, "wt")
	f.git(repo, "worktree", "add", "-q", wt)
	f.out(wt, "", "join")
	f.out(wt, "", "claim", "shared.txt")
	os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("x"), 0o644)
	f.git(repo, "add", "shared.txt")
	cmd = exec.Command("git", "commit", "-q", "-m", "claimed")
	cmd.Dir, cmd.Env = repo, f.env
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "claimed by alpha-wt") {
		t.Fatalf("a claimed file got through the launcher: %v\n%s", err, out)
	}
}

// The plugin version, the Go constant and both manifests move together; the
// launcher names binaries by the first, the binary reports the second.
func TestVersionsAgree(t *testing.T) {
	for _, p := range []string{"plugin.json", ".claude-plugin/plugin.json"} {
		b, err := os.ReadFile(filepath.Join("..", "..", p))
		if err != nil {
			t.Fatal(err)
		}
		var m struct{ Version string }
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if m.Version != cli.Version {
			t.Errorf("%s says %s, cli.Version is %s", p, m.Version, cli.Version)
		}
	}
}
