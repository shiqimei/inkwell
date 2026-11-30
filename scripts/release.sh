#!/bin/bash
# Builds release archives for every supported platform into dist/ with a SHA256SUMS file.
# Usage: scripts/release.sh v0.1.0
set -euo pipefail
version=$1
cd "$(dirname "$0")/.."
rm -rf dist && mkdir dist
for target in linux/amd64 linux/arm64 darwin/arm64 darwin/amd64; do
  os=${target%/*} arch=${target#*/}
  dir=dist/inkwell_${os}_${arch}
  mkdir -p "$dir"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$dir/inkwell" ./cmd/inkwell
  cp LICENSE README.md "$dir/"
  tar -czf "$dir.tar.gz" -C "$dir" inkwell LICENSE README.md
  rm -rf "$dir"
done
(cd dist && sha256sum *.tar.gz > SHA256SUMS)
cat dist/SHA256SUMS
