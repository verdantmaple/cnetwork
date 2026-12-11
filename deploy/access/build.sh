#!/usr/bin/env bash
# 编译访问白名单相关的两个客户端程序，打成发布包。
#
#   cnet-allow-client：使用端 IP 上报程序，Windows（.exe）和 Linux（amd64/arm64）各一份；
#   cnet-receiver：Ubuntu 服务器接收端，Linux（amd64/arm64）。
#
# 产物在 bin/cnet-access-release/，并打包成 bin/cnet-access-<日期>.tar.gz。
# 包里不含任何令牌或证书：server.crt 和令牌在部署时单独放。
# 服务器端 cnet-addressd 仍用 deploy/addresshub/build.sh 打包。
set -euo pipefail
repo=$(cd -- "$(dirname -- "$0")/../.." && pwd)
cd -- "$repo"
out="$repo/bin/cnet-access-release"
rm -rf "$out"
mkdir -p "$out"
export CGO_ENABLED=0
for arch in amd64 arm64; do
  GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$out/cnet-allow-client-linux-$arch" ./cmd/cnet-allow-client
  GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$out/cnet-receiver-linux-$arch" ./cmd/cnet-receiver
done
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "$out/cnet-allow-client.exe" ./cmd/cnet-allow-client
cp deploy/access/README.md deploy/access/allow-client.example.json deploy/access/receiver.example.json \
   deploy/access/cnet-allow-client.service deploy/access/cnet-receiver.service "$out/"
(
  cd -- "$out"
  sha256sum -- * > SHA256SUMS
)
# 日期按北京时间。
archive="$repo/bin/cnet-access-$(TZ=Asia/Shanghai date +%Y%m%d).tar.gz"
tar -czf "$archive" -C "$repo/bin" cnet-access-release
printf '%s\n' "$archive"
