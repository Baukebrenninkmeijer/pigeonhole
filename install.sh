#!/bin/sh
# pigeonhole installer: puts the pigeonhole binary for this machine in
# ~/.local/bin, checked against the SHA256SUMS of the GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/Baukebrenninkmeijer/pigeonhole/main/install.sh | sh
#
# Environment:
#   PIGEONHOLE_VERSION   install this release (1.0.0 or v1.0.0) instead of the latest
#   PIGEONHOLE_BIN_DIR   install here instead of ~/.local/bin
#   PIGEONHOLE_BASE_URL  the releases URL to use instead of
#                        https://github.com/Baukebrenninkmeijer/pigeonhole/releases
#                        (laid out like GitHub's: <base>/latest/download/<file>
#                        and <base>/download/v<version>/<file>); for testing
#
# Safe to run again: the binary is replaced atomically, and an identical one is
# left alone. Nothing is installed unless its checksum matches. No sudo.
#
# POSIX sh.

set -eu

say() { printf 'pigeonhole: %s\n' "$*"; }
die() { printf 'pigeonhole: %s\n' "$*" >&2; exit 1; }

case $(uname -s 2>/dev/null) in
  Darwin) os=darwin ;;
  Linux)  os=linux ;;
  *)      die "unsupported OS: $(uname -s 2>/dev/null). Releases exist for macOS and Linux." ;;
esac
case $(uname -m 2>/dev/null) in
  arm64|aarch64) arch=arm64 ;;
  x86_64|amd64)  arch=amd64 ;;
  *)             die "unsupported CPU: $(uname -m 2>/dev/null). Releases exist for amd64 and arm64." ;;
esac
asset=pigeonhole-$os-$arch

command -v curl >/dev/null 2>&1 || die "curl is required"

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | awk '{print $1}'
  else die "need sha256sum or shasum to check the download"
  fi
}

# Without an override only HTTPS is spoken; an explicit base URL (a mirror, or
# file:// in the tests) is the caller's decision.
if [ -n "${PIGEONHOLE_BASE_URL:-}" ]; then
  base=${PIGEONHOLE_BASE_URL%/}
  proto=
else
  base=https://github.com/Baukebrenninkmeijer/pigeonhole/releases
  proto='https'
fi
ver=${PIGEONHOLE_VERSION:-}
ver=${ver#v}
if [ -n "$ver" ]; then
  url=$base/download/v$ver
else
  url=$base/latest/download
fi

bindir=${PIGEONHOLE_BIN_DIR:-${HOME:?HOME is not set}/.local/bin}
dest=$bindir/pigeonhole

tmp=$(mktemp -d "${TMPDIR:-/tmp}/pigeonhole-install.XXXXXX") || die "cannot create a temporary directory"
trap 'rm -rf "$tmp"' EXIT INT TERM

fetch() { # fetch FILE: download $url/FILE into $tmp/FILE
  if [ -n "$proto" ]; then
    curl -fsSL --proto "=$proto" --tlsv1.2 --retry 2 --connect-timeout 15 --max-time 300 -o "$tmp/$1" "$url/$1"
  else
    curl -fsSL --retry 2 --connect-timeout 15 --max-time 300 -o "$tmp/$1" "$url/$1"
  fi
}

say "downloading $asset (${ver:+v$ver}${ver:-latest release})"
fetch SHA256SUMS || die "cannot download $url/SHA256SUMS"
fetch "$asset" || die "cannot download $url/$asset"

want=$(awk -v f="$asset" '{n=$2; sub(/^\*/, "", n)} n==f {print $1; exit}' "$tmp/SHA256SUMS")
[ -n "$want" ] || die "SHA256SUMS has no entry for $asset"
got=$(sha256 "$tmp/$asset")
if [ "$want" != "$got" ]; then
  die "checksum mismatch for $asset (expected $want, got $got); nothing was installed"
fi

mkdir -p "$bindir" || die "cannot create $bindir"
if [ -f "$dest" ] && [ ! -L "$dest" ] && [ "$(sha256 "$dest")" = "$got" ]; then
  say "$dest is already up to date"
else
  chmod 755 "$tmp/$asset"
  # Same directory, then rename: a running pigeonhole keeps its old file and
  # no reader ever sees a half-written one.
  if ! { cp "$tmp/$asset" "$dest.tmp.$$" && mv -f "$dest.tmp.$$" "$dest"; }; then
    rm -f "$dest.tmp.$$"
    die "cannot write $dest"
  fi
  say "installed $dest"
fi
"$dest" version 2>/dev/null || true

case ":${PATH:-}:" in
  *":$bindir:"*) ;;
  *)
    say "$bindir is not on your PATH. Add it, for example:"
    # shellcheck disable=SC2016  # the $PATH is for the reader to paste, not for us to expand
    printf '  export PATH="%s:$PATH"\n' "$bindir"
    ;;
esac
