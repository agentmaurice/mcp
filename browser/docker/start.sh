#!/bin/bash
set -euo pipefail

engine=${BROWSER_ENGINE:-lightpanda}
case "$engine" in
  lightpanda|chromium) ;;
  *) echo "Unsupported BROWSER_ENGINE (expected lightpanda or chromium)" >&2; exit 2 ;;
esac

mcp=(/usr/local/bin/browser-mcp -config "${BROWSER_CONFIG_PATH:-/app/configs/config.json}" "$@")
# External pools and explicit remote endpoints manage their own lifecycle.
if [[ ${BROWSER_BROWSER_POOL_MODE:-single} == external ]]; then
  exec "${mcp[@]}"
fi
port=9222
size=${BROWSER_BROWSER_POOL_SIZE:-1}
if [[ $engine == lightpanda ]]; then
  port=${LIGHTPANDA_PORT:-$port}
  size=${LIGHTPANDA_POOL_SIZE:-$size}
fi
endpoint=${BROWSER_BROWSER_CDP_ENDPOINT:-ws://127.0.0.1:$port}
if [[ $endpoint =~ ^ws://(127\.0\.0\.1|localhost):([0-9]+)/?$ ]]; then
  port=${BASH_REMATCH[2]}
else
  exec "${mcp[@]}"
fi
if [[ ! $port =~ ^[1-9][0-9]{0,4}$ || ! $size =~ ^[1-9][0-9]{0,4}$ ]] || (( port + size - 1 > 65535 )); then
  echo "Invalid local CDP port range" >&2
  exit 2
fi
# Do not override a mounted configuration file with synthetic defaults.
if [[ $engine == lightpanda && -n ${LIGHTPANDA_PORT:-} ]]; then
  export BROWSER_BROWSER_CDP_ENDPOINT="$endpoint"
fi
if [[ $engine == lightpanda && -n ${LIGHTPANDA_POOL_SIZE:-} ]]; then
  export BROWSER_BROWSER_POOL_SIZE="$size"
fi

pids=()
profile_root=
# shellcheck disable=SC2329 # Invoked by the EXIT trap.
cleanup() {
  trap - TERM INT
  if (( ${#pids[@]} )); then
    kill "${pids[@]}" 2>/dev/null || true
    wait "${pids[@]}" 2>/dev/null || true
  fi
  if [[ -n $profile_root ]]; then rm -rf -- "$profile_root"; fi
}
trap 'cleanup' EXIT
trap 'exit 0' TERM
trap 'exit 130' INT

if [[ $engine == chromium ]]; then
  profile_root=$(mktemp -d "${TMPDIR:-/tmp}/browser.XXXXXXXX")
else
  data=${LIGHTPANDA_DATA_DIR:-${TMPDIR:-/tmp}/lightpanda}
  if ! mkdir -p "$data" 2>/dev/null || [[ ! -w $data ]]; then
    data=${TMPDIR:-/tmp}/lightpanda
  fi
  cache=${LIGHTPANDA_CACHE_DIR:-$data/cache}
fi

for ((i = 0; i < size; i++)); do
  current=$((port + i))
  if [[ $engine == chromium ]]; then
    # Container isolation is required where nested Chromium sandboxing is unavailable.
    /usr/bin/chromium --headless --no-sandbox --disable-gpu --disable-dev-shm-usage \
      --disable-background-networking --no-first-run --no-default-browser-check \
      --remote-debugging-address=127.0.0.1 --remote-debugging-port="$current" \
      --user-data-dir="$profile_root/instance-$i" about:blank >&2 &
  else
    mkdir -p "$data/instance-$i" "$cache/instance-$i"
    XDG_DATA_HOME="$data/instance-$i" XDG_CACHE_HOME="$cache/instance-$i" \
      /opt/lightpanda/lightpanda serve --host 127.0.0.1 --port "$current" >&2 &
  fi
  pids+=("$!")
done

# Wait for CDP, keeping stdout exclusively for MCP when launched by the sidecar.
deadline=$((SECONDS + 30))
for ((i = 0; i < size; i++)); do
  current=$((port + i))
  until curl --noproxy '*' -fs --max-time 1 "http://127.0.0.1:$current/json/version" >/dev/null; do
    if ! kill -0 "${pids[i]}" 2>/dev/null || (( SECONDS >= deadline )); then
      echo "$engine failed to start on local CDP port $current" >&2
      exit 1
    fi
    sleep 0.1
  done
done

# Preserve stdin for stdio even when run as a background child of this supervisor.
"${mcp[@]}" <&0 &
mcp_pid=$!
pids+=("$mcp_pid")
status=0
wait -n -p finished "${pids[@]}" || status=$?
if [[ ${finished:-} != "$mcp_pid" ]]; then
  echo "$engine exited unexpectedly" >&2
  exit 1
fi
exit "$status"
