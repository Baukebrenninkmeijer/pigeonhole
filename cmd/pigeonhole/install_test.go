package main

// install.sh against a fake release directory on disk, through the
// PIGEONHOLE_BASE_URL override: checksum pass, checksum fail, pinned
// versions, re-runs. No network.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// release lays out a directory like GitHub's release downloads:
//
//	latest/download/{asset,SHA256SUMS}
//	download/v<version>/{asset,SHA256SUMS}
type release struct{ dir, asset string }

func newRelease(t *testing.T) release {
	t.Helper()
	return release{dir: t.TempDir(), asset: "pigeonhole-" + platform(t)}
}

// publish writes an asset whose SHA256SUMS line says sum (the real one when
// sum is empty) under sub ("latest/download" or "download/v1.2.3").
func (r release) publish(t *testing.T, sub, payload, sum string) {
	t.Helper()
	d := filepath.Join(r.dir, filepath.FromSlash(sub))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if sum == "" {
		h := sha256.Sum256([]byte(payload))
		sum = hex.EncodeToString(h[:])
	}
	os.WriteFile(filepath.Join(d, r.asset), []byte(payload), 0o644)
	os.WriteFile(filepath.Join(d, "SHA256SUMS"), []byte("0000  some-other-file\n"+sum+"  "+r.asset+"\n"), 0o644)
}

func script(version string) string { return "#!/bin/sh\necho 'pigeonhole " + version + "'\n" }

func runInstall(t *testing.T, r release, home string, env ...string) (out, errs string, code int) {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	cmd := exec.Command("/bin/sh", filepath.Join("..", "..", "install.sh"))
	cmd.Env = append([]string{"HOME=" + home, "PATH=/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin", "TMPDIR=" + t.TempDir(),
		"PIGEONHOLE_BASE_URL=file://" + r.dir}, env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return o.String(), e.String(), code
}

func TestInstallVerifiesChecksumAndInstalls(t *testing.T) {
	r := newRelease(t)
	r.publish(t, "latest/download", script("2.0.0"), "")
	home := t.TempDir()
	dest := filepath.Join(home, ".local", "bin", "pigeonhole")

	out, errs, code := runInstall(t, r, home)
	if code != 0 {
		t.Fatalf("install failed: %d\n%s%s", code, out, errs)
	}
	fi, err := os.Stat(dest)
	if err != nil || fi.Mode()&0o111 == 0 {
		t.Fatalf("binary not installed and executable: %v", err)
	}
	for _, want := range []string{"installed " + dest, "pigeonhole 2.0.0", "is not on your PATH", `export PATH="` + filepath.Dir(dest)} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if left, _ := filepath.Glob(dest + ".tmp.*"); len(left) > 0 {
		t.Errorf("temporary file left: %v", left)
	}

	// Run it again: same file, untouched.
	before, _ := os.Stat(dest)
	out, _, code = runInstall(t, r, home)
	after, _ := os.Stat(dest)
	if code != 0 || !strings.Contains(out, "already up to date") || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("a re-run must leave an identical binary alone: code %d\n%s", code, out)
	}

	// A newer release replaces it atomically.
	r.publish(t, "latest/download", script("2.1.0"), "")
	out, _, code = runInstall(t, r, home)
	if b, _ := os.ReadFile(dest); code != 0 || !strings.Contains(string(b), "2.1.0") {
		t.Fatalf("upgrade: code %d\n%s", code, out)
	}
}

func TestInstallRefusesAChecksumMismatch(t *testing.T) {
	r := newRelease(t)
	r.publish(t, "latest/download", script("6.6.6"), strings.Repeat("a", 64))
	home := t.TempDir()
	dest := filepath.Join(home, ".local", "bin", "pigeonhole")

	out, errs, code := runInstall(t, r, home)
	if code == 0 || !strings.Contains(errs, "checksum mismatch") {
		t.Fatalf("a bad checksum must fail the install: code %d\n%s%s", code, out, errs)
	}
	if exists(dest) {
		t.Fatal("a binary that failed its checksum was installed")
	}

	// And a good binary already in place survives a later bad download.
	os.MkdirAll(filepath.Dir(dest), 0o755)
	os.WriteFile(dest, []byte(script("1.0.0")), 0o755)
	if _, _, code := runInstall(t, r, home); code == 0 {
		t.Fatal("bad checksum accepted over an existing install")
	}
	if b, _ := os.ReadFile(dest); string(b) != script("1.0.0") {
		t.Fatal("the existing binary was replaced by a download that failed its checksum")
	}

	// A SHA256SUMS that does not list the asset is no better.
	r.publish(t, "latest/download", script("6.6.6"), "")
	os.WriteFile(filepath.Join(r.dir, "latest", "download", "SHA256SUMS"), []byte(strings.Repeat("b", 64)+"  something-else\n"), 0o644)
	if _, errs, code := runInstall(t, r, t.TempDir()); code == 0 || !strings.Contains(errs, "no entry") {
		t.Fatalf("missing checksum entry: code %d %s", code, errs)
	}
}

func TestInstallPinnedVersionAndBinDir(t *testing.T) {
	r := newRelease(t)
	r.publish(t, "latest/download", script("9.0.0"), "")
	r.publish(t, "download/v1.2.3", script("1.2.3"), "")
	home := t.TempDir()
	bindir := filepath.Join(t.TempDir(), "mybin")

	for _, v := range []string{"1.2.3", "v1.2.3"} {
		os.RemoveAll(bindir)
		out, errs, code := runInstall(t, r, home, "PIGEONHOLE_VERSION="+v, "PIGEONHOLE_BIN_DIR="+bindir, "PATH="+bindir+":/usr/bin:/bin")
		if code != 0 {
			t.Fatalf("PIGEONHOLE_VERSION=%s: %d\n%s%s", v, code, out, errs)
		}
		if b, _ := os.ReadFile(filepath.Join(bindir, "pigeonhole")); !strings.Contains(string(b), "1.2.3") {
			t.Fatalf("PIGEONHOLE_VERSION=%s installed %q", v, b)
		}
		if strings.Contains(out, "not on your PATH") {
			t.Errorf("no PATH hint expected when the directory is on PATH:\n%s", out)
		}
	}
	if exists(filepath.Join(home, ".local", "bin", "pigeonhole")) {
		t.Error("PIGEONHOLE_BIN_DIR was ignored")
	}

	// A release that does not exist installs nothing.
	if _, _, code := runInstall(t, r, home, "PIGEONHOLE_VERSION=7.7.7"); code == 0 {
		t.Fatal("a missing release must fail")
	}
}
