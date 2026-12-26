#!/bin/bash
# Usage: docker/test-engines.sh <lightpanda|chromium> <standalone-image> [sidecar-image]
# Uses only container loopback. No broker, credentials or published ports are needed.
set -euo pipefail

engine=${1:?expected engine}
standalone=${2:?expected standalone image}
case "$engine" in
  lightpanda) other=chromium ;;
  chromium) other=lightpanda ;;
  *) exit 2 ;;
esac
run=(docker run --network none --platform linux/amd64 --cap-drop=ALL --security-opt=no-new-privileges)
container=
cleanup() {
  if [[ -n $container ]]; then docker rm -f "$container" >/dev/null; fi
}
trap cleanup EXIT

check_pool() {
  container=$("${run[@]}" -di -e BROWSER_BROWSER_POOL_MODE=internal -e BROWSER_BROWSER_POOL_SIZE=2 \
    -e BROWSER_BROWSER_CDP_ENDPOINT=ws://127.0.0.1:9311 "$@")
  docker exec "$container" bash -ec '
    [[ $BROWSER_ENGINE == "$1" && $(id -u) != 0 ]]
    if [[ $1 == lightpanda ]]; then
      [[ -x /opt/lightpanda/lightpanda && ! -x /usr/bin/chromium ]]
    else
      [[ -x /usr/bin/chromium && ! -x /opt/lightpanda/lightpanda ]]
    fi
    for port in 9311 9312; do
      curl -fsS --retry-connrefused --retry 8 --retry-delay 1 --max-time 2 \
        "http://127.0.0.1:$port/json/version" | grep -q webSocketDebuggerUrl
    done
  ' bash "$engine"
  if [[ $1 == "$standalone" ]]; then
    docker exec "$container" curl -fsS --retry-connrefused --retry 8 --retry-delay 1 --max-time 2 \
      http://127.0.0.1:8085/health >/dev/null
  fi
  docker stop --timeout 10 "$container" >/dev/null
  [[ $(docker inspect -f '{{.State.ExitCode}}' "$container") == 0 ]]
  cleanup
  container=
}

check_pool "$standalone"
if [[ -n ${3:-} ]]; then
  check_pool --entrypoint /usr/local/bin/run-browser-stdio.sh "$3"
fi

# A missing or unknown engine must never silently use the other binary.
for value in "$other" unknown; do
  status=0
  "${run[@]}" --rm -e BROWSER_ENGINE="$value" "$standalone" -help >/dev/null 2>&1 || status=$?
  [[ $status == 1 || $status == 2 ]]
done
status=0
"${run[@]}" --rm -e BROWSER_BROWSER_CDP_ENDPOINT=ws://127.0.0.1:65535 \
  -e BROWSER_BROWSER_POOL_SIZE=2 "$standalone" -help >/dev/null 2>&1 || status=$?
[[ $status == 2 ]]

# External CDP does not require the bundled binary.
for setting in BROWSER_BROWSER_POOL_MODE=external BROWSER_BROWSER_CDP_ENDPOINT=ws://remote:9222; do
  "${run[@]}" --rm -e BROWSER_ENGINE="$other" -e "$setting" "$standalone" -help >/dev/null 2>&1
done
echo "$engine image checks passed"
