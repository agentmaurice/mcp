#!/bin/bash
# Shared by the standalone and sidecar builds, including Dagger.
set -euo pipefail

packages=(ca-certificates curl)
case "${1:-}" in
  lightpanda) ;;
  chromium) packages+=(chromium fonts-liberation) ;;
  *) echo "Unsupported BROWSER_ENGINE (expected lightpanda or chromium)" >&2; exit 2 ;;
esac
apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${packages[@]}"
rm -rf /var/lib/apt/lists/*

if [[ $1 == lightpanda ]]; then
  url=https://github.com/lightpanda-io/browser/releases/download/1.0.11/lightpanda-x86_64-linux
  sha256=8734662871929c56651670a4ce382d5a08e8aa701db5cff333fff8296a1ec120
  mkdir -p /opt/lightpanda
  curl -fsSL --retry 3 -o /opt/lightpanda/lightpanda "$url"
  echo "$sha256  /opt/lightpanda/lightpanda" | sha256sum -c -
  chmod 0555 /opt/lightpanda/lightpanda
fi
