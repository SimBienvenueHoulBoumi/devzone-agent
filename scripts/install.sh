#!/bin/sh
# Installe devzonectl (autonome) sur macOS ou Linux depuis la dernière release, somme SHA-256 vérifiée.
#   curl -fsSL https://raw.githubusercontent.com/SimBienvenueHoulBoumi/devzone-agent/main/scripts/install.sh | sh
# Variables : DEVZONECTL_VERSION (vX.Y.Z, défaut : dernière release), DEVZONECTL_BIN (dossier, défaut ~/.local/bin),
# DEVZONECTL_BASE_URL (miroir des archives, prioritaire sur la version).
set -eu

repo="SimBienvenueHoulBoumi/devzone-agent"
bindir="${DEVZONECTL_BIN:-$HOME/.local/bin}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "devzonectl: unsupported system $(uname -s) (Windows: use install.ps1)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) echo "devzonectl: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

if [ -n "${DEVZONECTL_BASE_URL:-}" ]; then
  base="$DEVZONECTL_BASE_URL"
elif [ -n "${DEVZONECTL_VERSION:-}" ]; then
  base="https://github.com/$repo/releases/download/$DEVZONECTL_VERSION"
else
  base="https://github.com/$repo/releases/latest/download"
fi
archive="devzonectl_${os}_${arch}.tar.gz"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

curl -fsSL -o "$tmp/$archive" "$base/$archive"
curl -fsSL -o "$tmp/SHA256SUMS" "$base/SHA256SUMS"
expected="$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/SHA256SUMS")"
if command -v sha256sum >/dev/null 2>&1; then
  actual="$(sha256sum "$tmp/$archive" | awk '{ print $1 }')"
else
  actual="$(shasum -a 256 "$tmp/$archive" | awk '{ print $1 }')"
fi
if [ -z "$expected" ] || [ "$expected" != "$actual" ]; then
  echo "devzonectl: checksum mismatch for $archive, nothing installed" >&2
  exit 1
fi

tar -xzf "$tmp/$archive" -C "$tmp" devzonectl
mkdir -p "$bindir"
install -m 0755 "$tmp/devzonectl" "$bindir/devzonectl"
echo "devzonectl $("$bindir/devzonectl" version) installed in $bindir"
case ":$PATH:" in
  *":$bindir:"*) ;;
  *) echo "add $bindir to your PATH, e.g.: export PATH=\"$bindir:\$PATH\"" ;;
esac
