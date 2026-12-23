#!/usr/bin/env bash
# Construit les archives de devzonectl (autonome) pour chaque système, avec leurs sommes SHA-256.
# Usage : scripts/build-devzonectl.sh vX.Y.Z [dossier de sortie, défaut dist]
set -euo pipefail

tag="${1:?usage: build-devzonectl.sh vX.Y.Z [dist]}"
out="${2:-dist}"
[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "tag $tag: vX.Y.Z expected" >&2; exit 1; }

rm -rf "$out"
mkdir -p "$out"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

for target in darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do
  os="${target%/*}"
  arch="${target#*/}"
  name="devzonectl_${os}_${arch}"
  bin="devzonectl"
  [[ "$os" == windows ]] && bin="devzonectl.exe"
  mkdir -p "$work/$name"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w -X main.version=$tag" -o "$work/$name/$bin" ./cmd/devzonectl
  # Archives reproductibles : ordre, dates et propriétaires figés.
  if [[ "$os" == windows ]]; then
    (cd "$work/$name" && find . -type f -exec touch -t 202001010000 {} + && zip -qX "../$name.zip" ./*)
    mv "$work/$name.zip" "$out/"
  else
    tar -C "$work/$name" --owner=0 --group=0 --numeric-owner --mtime='2020-01-01' --sort=name -czf "$out/$name.tar.gz" . 2>/dev/null \
      || tar -C "$work/$name" -czf "$out/$name.tar.gz" .
  fi
done

sum() {
  if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}
(cd "$out" && sum ./*.tar.gz ./*.zip | sed 's# \./# #' > SHA256SUMS)
cat "$out/SHA256SUMS"
