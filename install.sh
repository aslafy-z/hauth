#!/bin/sh
# Installs the hauth binary, then runs `hauth setup` with the arguments given.
#
#   curl -fsSL https://raw.githubusercontent.com/aslafy-z/hauth/main/install.sh | sh
#   curl -fsSL ... | sudo sh -s -- --as agent --podman --owner you@example.com
#
# HAUTH_VERSION   version to install, e.g. 0.2.0 (default: the latest release)
# HAUTH_BIN_DIR   where to put it (default: /usr/local/bin as root,
#                 ~/.local/bin otherwise)
set -eu

repo=aslafy-z/hauth

fail() {
  echo "hauth install: $*" >&2
  exit 1
}

need() {
  command -v "$1" >/dev/null 2>&1 || fail "$1 is required"
}

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 --proto '=https' -o "$2" "$1"
  else
    wget -q -O "$2" "$1"
  fi || fail "could not download $1"
}

# Everything runs from main, called on the last line, so a download cut short
# runs nothing.
main() {
  command -v curl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1 || fail "curl or wget is required"
  need tar

  case "$(uname -s)" in
    Linux) os=linux check="sha256sum -c -" ;;
    Darwin) os=darwin check="shasum -a 256 -c -" ;;
    *) fail "this script is for Linux and macOS" ;;
  esac
  need "${check%% *}"
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "unsupported processor: $(uname -m)" ;;
  esac

  if [ -n "${HAUTH_BIN_DIR:-}" ]; then
    bin_dir=$HAUTH_BIN_DIR
  elif [ "$(id -u)" = 0 ]; then
    bin_dir=/usr/local/bin
  else
    bin_dir=$HOME/.local/bin
  fi

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT

  if [ -n "${HAUTH_VERSION:-}" ]; then
    base=https://github.com/$repo/releases/download/v${HAUTH_VERSION#v}
  else
    base=https://github.com/$repo/releases/latest/download
  fi
  fetch "$base/checksums.txt" "$tmp/checksums.txt"
  line=$(grep -E "^[0-9a-f]{64}  hauth_[^ /]+_${os}_$arch\\.tar\\.gz\$" "$tmp/checksums.txt") ||
    fail "this release has no build for $os/$arch"
  archive=${line#*  }
  version=${archive#hauth_}
  version=${version%"_${os}_$arch.tar.gz"}
  case "$("$bin_dir/hauth" version 2>/dev/null)" in
    "hauth $version "*)
      echo "hauth $version is already in $bin_dir"
      finish "$@"
      return
      ;;
  esac
  fetch "$base/$archive" "$tmp/$archive"
  (cd "$tmp" && echo "$line" | $check >/dev/null) || fail "the download does not match its checksum"

  tar -xzf "$tmp/$archive" -C "$tmp" hauth
  mkdir -p "$bin_dir"
  # A rename replaces a running binary safely.
  cp "$tmp/hauth" "$bin_dir/.hauth.new"
  chmod 0755 "$bin_dir/.hauth.new"
  mv -f "$bin_dir/.hauth.new" "$bin_dir/hauth"
  echo "installed $("$bin_dir/hauth" version | head -n 1) in $bin_dir"

  finish "$@"
}

finish() {
  if [ $# -gt 0 ]; then
    "$bin_dir/hauth" setup "$@"
  elif [ "$os" = darwin ]; then
    echo "next: HAUTH_STORE=none $bin_dir/hauth agent"
  else
    echo "next: $bin_dir/hauth setup"
  fi
}

main "$@"
