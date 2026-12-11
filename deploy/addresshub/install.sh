#!/usr/bin/env bash
set -euo pipefail
if [[ $EUID -ne 0 ]]; then
  echo 'Run with sudo: sudo bash install.sh <public-ip> [api-port]' >&2
  exit 1
fi
cd -- "$(dirname -- "$0")"
# public-ip has no default: it is this server's own public IPv4 and goes into the
# TLS certificate. It is required on first install (when server.json does not exist yet).
public_ip=${1:-}
if [[ -z $public_ip && ! -f /etc/cnet-addressd/server.json ]]; then
  echo 'First install needs the server public IPv4: sudo bash install.sh <public-ip> [api-port]' >&2
  exit 1
fi
api_port=${2:-58119}
if [[ ! $api_port =~ ^[0-9]{1,5}$ ]] || ((10#$api_port < 1024 || 10#$api_port > 65535)); then
  echo 'API port must be between 1024 and 65535.' >&2
  exit 1
fi
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo 'Unsupported CPU architecture' >&2; exit 1 ;;
esac
binary="cnet-addressd-linux-$arch"
if [[ ! -f $binary ]]; then echo "Missing $binary; use the release archive." >&2; exit 1; fi
sha256sum --check --status SHA256SUMS
if ! getent group cnet-addressd >/dev/null; then groupadd --system cnet-addressd; fi
if ! id cnet-addressd >/dev/null 2>&1; then
  useradd --system --gid cnet-addressd --home-dir /var/lib/cnet-addressd --no-create-home --shell /usr/sbin/nologin cnet-addressd
fi
install -d -o root -g cnet-addressd -m 0750 /etc/cnet-addressd
install -d -o cnet-addressd -g cnet-addressd -m 0700 /var/lib/cnet-addressd
# Replacing via rename also works while an older binary is running.
install -o root -g root -m 0755 "$binary" /usr/local/bin/cnet-addressd.new
mv -f /usr/local/bin/cnet-addressd.new /usr/local/bin/cnet-addressd
if [[ ! -f /etc/cnet-addressd/server.json ]]; then
  /usr/local/bin/cnet-addressd -init /etc/cnet-addressd -public-ip "$public_ip" -listen "0.0.0.0:$api_port"
else
  echo 'Existing configuration and credentials preserved; IP/port arguments apply only to first install.'
fi
chown root:cnet-addressd /etc/cnet-addressd/server.json /etc/cnet-addressd/server.key
chmod 0640 /etc/cnet-addressd/server.json /etc/cnet-addressd/server.key
chmod 0644 /etc/cnet-addressd/server.crt
install -o root -g root -m 0644 cnet-addressd.service /etc/systemd/system/cnet-addressd.service
install -d -o root -g root -m 0755 /usr/local/share/doc/cnet-addressd
install -o root -g root -m 0644 README.md /usr/local/share/doc/cnet-addressd/README.md
systemctl daemon-reload
systemctl enable cnet-addressd
systemctl restart cnet-addressd
systemctl --no-pager --full status cnet-addressd
printf '\nInstallation finished. Open the configured TCP API port in the cloud security group and host firewall.\n'
printf 'Credentials: /etc/cnet-addressd/server.json (do not share).\nClient trust certificate: /etc/cnet-addressd/server.crt (public).\n'
