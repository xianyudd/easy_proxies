#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 ]]; then
  printf 'usage: bash %s IMAGE\n' "$0" >&2
  exit 2
fi

work=$(mktemp -d)
container=
cleanup() {
  local rc=$?
  if [[ -n $container ]] && ! timeout 20s docker rm -f "$container" >/dev/null; then
    printf 'Candidate container needs cleanup: %s\n' "$container" >&2
    rc=1
  fi
  rm -rf -- "$work"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
chmod 755 "$work"
cat > "$work/config.yaml" <<'YAML'
mode: pool
listener:
  address: 127.0.0.1
  port: 2323
management:
  enabled: true
  listen: 127.0.0.1:19091
  probe_target: http://127.0.0.1:1/
geoip:
  enabled: false
android_proxy:
  enabled: false
subscription_refresh:
  enabled: false
quality_check:
  enabled: false
nodes:
  - name: image-smoke
    uri: socks5://127.0.0.1:1
YAML
chmod 644 "$work/config.yaml"
container=$(docker create --pull=never --network none -v "$work/config.yaml:/tmp/ep-smoke.yaml:ro" \
  "$1" --config /tmp/ep-smoke.yaml)
docker start "$container" >/dev/null

request() {
  # The inner shell expands its own $1 inside the container.
  # shellcheck disable=SC2016
  timeout 8s docker exec "$container" bash -ec '
    exec 3<>/dev/tcp/127.0.0.1/19091
    printf "GET %s HTTP/1.0\r\nHost: localhost\r\n\r\n" "$1" >&3
    cat <&3
  ' bash "$1"
}

ready=false
for _ in {1..20}; do
  if request /api/nodes > "$work/api.http" 2>/dev/null; then
    if python3 -I - "$work/api.http" <<'PY'
import json
import sys
from pathlib import Path

headers, _, body = Path(sys.argv[1]).read_bytes().partition(b'\r\n\r\n')
assert headers.split()[1] == b'200'
assert json.loads(body)['total_nodes'] == 1
PY
    then
      ready=true
      break
    fi
  fi
  [[ $(docker inspect -f '{{.State.Running}}' "$container") == true ]] || break
  sleep 1
done
if [[ $ready != true ]]; then
  docker logs --tail 40 "$container" >&2 || true # Synthetic config only.
  printf 'Candidate management API did not become ready\n' >&2
  exit 1
fi

request / > "$work/index.http"
asset=$(python3 -I - "$work/index.http" <<'PY'
import re
import sys
from pathlib import Path

headers, _, body = Path(sys.argv[1]).read_bytes().partition(b'\r\n\r\n')
assert headers.split()[1] == b'200'
script = re.search(rb'<script\b[^>]*\bsrc="(/assets/index-[\w-]+\.js)"', body)
assert script, 'Built React entry script missing (legacy page or incomplete build)'
print(script[1].decode())
PY
)
request "$asset" > "$work/asset.http"
python3 -I - "$work/asset.http" <<'PY'
import sys
from pathlib import Path

headers, _, body = Path(sys.argv[1]).read_bytes().partition(b'\r\n\r\n')
assert headers.split()[1] == b'200'
assert b'javascript' in headers.lower() and body.strip(), 'React asset did not serve JavaScript'
PY
printf 'Candidate passed management API and embedded WebUI checks\n'
