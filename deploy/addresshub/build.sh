#!/usr/bin/env bash
set -euo pipefail
repo=$(cd -- "$(dirname -- "$0")/../.." && pwd)
cd -- "$repo"
release_dir="$repo/bin/cnet-addressd-release"
mkdir -p "$release_dir"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' \
    -o "$release_dir/cnet-addressd-linux-$arch" ./cmd/cnet-addressd
done
cp deploy/addresshub/install.sh deploy/addresshub/cnet-addressd.service deploy/addresshub/README.md "$release_dir/"
(
  cd -- "$release_dir"
  sha256sum cnet-addressd-linux-amd64 cnet-addressd-linux-arm64 install.sh cnet-addressd.service README.md > SHA256SUMS
)
archive="$repo/bin/cnet-addressd-linux-$(date -u +%Y%m%d).tar.gz"
tar -czf "$archive" -C "$repo/bin" cnet-addressd-release
printf '%s\n' "$archive"
