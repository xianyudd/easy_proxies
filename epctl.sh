#!/usr/bin/env bash
set -euo pipefail

# Easy Proxies local/isolated service controller.
# Default profile is production/local. Use EP_PROFILE=isolated or isolated:* aliases
# for the disposable instance. Stop/restart only touches the active profile.

CONFIG_FILE_WAS_SET="${CONFIG_FILE+x}"
BIN_WAS_SET="${BIN+x}"
LOG_FILE_WAS_SET="${LOG_FILE+x}"
PID_FILE_WAS_SET="${PID_FILE+x}"
WEBUI_URL_WAS_SET="${WEBUI_URL+x}"

EP_PROFILE="${EP_PROFILE:-prod}"
EPCTL_PROC_ROOT="${EPCTL_PROC_ROOT:-/proc}"
case "${1:-}" in
  isolated:*|service:isolated:*) EP_PROFILE="isolated" ;;
esac

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if [ "$EP_PROFILE" = "isolated" ]; then
  [ -n "$CONFIG_FILE_WAS_SET" ] || CONFIG_FILE="/tmp/easy_proxies_isolated.yaml"
  [ -n "$BIN_WAS_SET" ] || BIN="/tmp/easy_proxies_isolated"
  [ -n "$LOG_FILE_WAS_SET" ] || LOG_FILE="/tmp/easy_proxies_isolated.log"
  [ -n "$PID_FILE_WAS_SET" ] || PID_FILE="/tmp/easy_proxies_isolated.pid"
  [ -n "$WEBUI_URL_WAS_SET" ] || WEBUI_URL="http://127.0.0.1:19093"
else
  [ -n "$CONFIG_FILE_WAS_SET" ] || CONFIG_FILE="config.yaml"
  [ -n "$BIN_WAS_SET" ] || BIN="./easy_proxies_local"
  [ -n "$LOG_FILE_WAS_SET" ] || LOG_FILE="/tmp/easy_proxies.run.log"
  [ -n "$PID_FILE_WAS_SET" ] || PID_FILE="/tmp/easy_proxies.pid"
  [ -n "$WEBUI_URL_WAS_SET" ] || WEBUI_URL="http://127.0.0.1:9091"
fi

WEBUI_TOKEN="${WEBUI_TOKEN:-}"
if [ "$EP_PROFILE" = "isolated" ]; then
  WEBUI_PASSWORD="${WEBUI_PASSWORD:-ep123}"
else
  WEBUI_PASSWORD="${WEBUI_PASSWORD:-}"
fi

ADB_SERIAL="${ADB_SERIAL:-192.168.1.118:5555}"
TEST_URL="${TEST_URL:-http://cp.cloudflare.com/generate_204}"
TIMEOUT="${TIMEOUT:-10}"
RETRIES="${RETRIES:-3}"
if [ -z "${START_TIMEOUT+x}" ]; then
  if [ "$EP_PROFILE" = "isolated" ]; then
    START_TIMEOUT=90
  else
    START_TIMEOUT=20
  fi
fi
STOP_TIMEOUT="${STOP_TIMEOUT:-30}"
KILL_TIMEOUT="${KILL_TIMEOUT:-8}"
BUILD_TAGS="${BUILD_TAGS:-with_utls with_quic with_grpc with_wireguard with_gvisor with_clash_api}"

usage() {
  cat <<'EOF'
Easy Proxies control

Usage:
  ./epctl.sh <command> [args]
  EP_PROFILE=isolated ./epctl.sh <command> [args]

Service:
  service:start | start                 Start active profile in background
  service:stop | stop                   Stop only active profile process
  service:restart | restart             Restart active profile
  container:deploy --help              Show verified bind-mounted binary deployment and recovery options
  service:status | status               Show process, WebUI, ports, nodes
  service:build                         Build local binary for active profile

Isolated profile aliases:
  isolated:config                       Write /tmp/easy_proxies_isolated.yaml
  isolated:build                        Build /tmp/easy_proxies_isolated
  isolated:start                        Start isolated instance on WebUI :19093
  isolated:run                          Run isolated instance in foreground (sandbox/debug)
  isolated:stop                         Stop isolated instance only
  isolated:restart                      Rebuild and restart isolated instance
  isolated:status                       Show isolated status
  isolated:logs [N]                     Tail isolated log
  isolated:logs-follow                  Follow isolated log

Logs:
  logs:tail | logs [N]                  Show last N log lines, default 120
  logs:follow | logs-follow             Follow runtime log

Proxy:
  proxy:test | test [region]            Test region proxy port, default jp
  proxy:regions | regions               Show configured/default region ports
  hy2:routes [gateway]                   Print Windows route commands for Hy2 hosts, default gateway 192.168.8.1
  proxy:routes [gateway] [protocols]     Print Windows route commands for comma-separated protocols, default hysteria2,hy2,anytls

IP Reputation:
  reputation:check <region> [count]     Check IP reputation via WebUI API
  reputation:cache                      Show reputation cache summary

Cloudflare Score:
  cf:check <region> [count]             Check CF score for available nodes
  cf:check-all [region]                 Check all nodes, including unavailable
  cf:cache                              Show CF score cache summary

WebUI development:
  web:dev                               Start Vite dev server
  web:typecheck                         Run TypeScript typecheck
  web:build                             Build React WebUI assets

ADB:
  adb:set [region]                      Set adb reverse/global proxy
  adb:status                            Show adb reverse/proxy settings
  adb:clear                             Clear Android global proxy settings

Environment:
  EP_PROFILE=prod|isolated              Active profile, default prod
  CONFIG_FILE=config.yaml               Active config path
  BIN=./easy_proxies_local              Active binary path
  LOG_FILE=/tmp/easy_proxies.run.log    Active log path
  PID_FILE=/tmp/easy_proxies.pid        Active PID path
  WEBUI_URL=http://127.0.0.1:9091       Active WebUI base URL
  WEBUI_TOKEN=<session token, optional>
  WEBUI_PASSWORD=<WebUI password, optional; never printed>
  EP_KEEP_PROXY_ENV=1                   Preserve proxy env for service process
EOF
}

clean_proxy_env() {
  unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY
}

strip_quotes() {
  sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' -e 's/^"//' -e 's/"$//'
}

cfg_value() {
  local section="$1" key="$2" file="${3:-$CONFIG_FILE}"
  [ -f "$file" ] || return 0
  awk -v section="$section" -v key="$key" '
    $0 ~ "^" section ":" {in_section=1; next}
    in_section && $0 ~ "^[^[:space:]]" {in_section=0}
    in_section && $1 == key":" {
      sub(/^[^:]+:[[:space:]]*/, "", $0)
      gsub(/^"|"$/, "", $0)
      print $0
      exit
    }
  ' "$file" | strip_quotes
}

cfg_top_value() {
  local key="$1" file="${2:-$CONFIG_FILE}"
  [ -f "$file" ] || return 0
  awk -v key="$key" '$1 == key":" {sub(/^[^:]+:[[:space:]]*/, "", $0); print; exit}' "$file" | strip_quotes
}

webui_host_port() {
  local url="${WEBUI_URL#http://}"
  url="${url#https://}"
  url="${url%%/*}"
  echo "$url"
}

webui_port() {
  webui_host_port | awk -F: '{print $NF}'
}

configured_host() {
  local value="$1"
  value="${value#http://}"
  value="${value#https://}"
  value="${value%%/*}"
  if [[ "$value" == *:* ]]; then
    echo "${value%:*}"
  else
    echo "127.0.0.1"
  fi
}

configured_listen_port() {
  local value="$1"
  value="${value#http://}"
  value="${value#https://}"
  value="${value%%/*}"
  echo "${value##*:}"
}

configured_port() {
  local section="$1" key="$2" fallback="$3"
  local val
  val="$(cfg_value "$section" "$key" || true)"
  echo "${val:-$fallback}"
}

configured_region_port() {
  local region="$1"
  [ -f "$CONFIG_FILE" ] || return 1
  awk -v region="$region" '
    /^android_proxy:/ {in_android=1; next}
    in_android && /^[^[:space:]]/ {in_android=0}
    in_android && /^[[:space:]]+region_ports:/ {in_regions=1; next}
    in_regions && /^[[:space:]]{4}[^[:space:]]+:/ {
      k=$1; sub(/:/,"",k)
      if (k==region) {print $2; exit}
    }
    in_regions && /^[[:space:]]{2}[^[:space:]]+:/ {in_regions=0}
  ' "$CONFIG_FILE"
}

region_port() {
  local region="${1:-jp}" base custom offset
  case "$region" in
    all) echo all; return ;;
    us) offset=0 ;;
    jp) offset=1 ;;
    hk) offset=2 ;;
    sg) offset=3 ;;
    tw) offset=4 ;;
    kr) offset=5 ;;
    in) offset=6 ;;
    ae) offset=7 ;;
    au) offset=9 ;;
    other) offset=10 ;;
    de) offset=11 ;;
    ca) offset=13 ;;
    gb) offset=14 ;;
    ch) offset=18 ;;
    *) echo "[ERROR] Unknown region: $region" >&2; exit 2 ;;
  esac
  custom="$(configured_region_port "$region" || true)"
  if [ -n "$custom" ]; then
    echo "$custom"
    return
  fi
  base="$(configured_port android_proxy base_port 13001)"
  echo $((base + offset))
}

show_regions() {
  local r
  echo "Region ports (${CONFIG_FILE}):"
  for r in us jp hk sg tw kr in ae au other de ca gb ch; do
    printf '  %-6s %s\n' "$r" "$(region_port "$r")"
  done
}

json_pretty() {
  if command -v jq >/dev/null 2>&1; then jq .; else cat; fi
}

webui_api_optional() {
  local method="$1" path="$2" body="${3:-}"
  local url="${WEBUI_URL%/}${path}"
  local curl_args=(--noproxy '*' --max-time "$TIMEOUT" -sS -X "$method" -H 'Accept: application/json')
  local cookie_jar=""
  clean_proxy_env
  if [ -n "$WEBUI_TOKEN" ]; then
    curl_args+=(-H "Authorization: Bearer ${WEBUI_TOKEN}")
  elif [ -n "$WEBUI_PASSWORD" ]; then
    cookie_jar="$(mktemp -t epctl-webui-cookie.XXXXXX)"
    local auth_code
    auth_code="$(printf '{"password":"%s"}' "$WEBUI_PASSWORD" | curl --noproxy '*' --max-time "$TIMEOUT" -sS -o /dev/null -w '%{http_code}' -c "$cookie_jar" -H 'Content-Type: application/json' -X POST --data-binary @- "${WEBUI_URL%/}/api/auth" || true)"
    if [ "$auth_code" != "200" ]; then
      rm -f "$cookie_jar"
      return 1
    fi
    curl_args+=(-b "$cookie_jar")
  fi
  if [ -n "$body" ]; then
    curl_args+=(-H 'Content-Type: application/json' --data-binary "$body")
  fi
  local response_file status
  response_file="$(mktemp -t epctl-webui-response.XXXXXX)"
  status="$(curl "${curl_args[@]}" -o "$response_file" -w '%{http_code}' "$url" || true)"
  [ -z "$cookie_jar" ] || rm -f "$cookie_jar"
  if ! [[ "$status" =~ ^[0-9]+$ ]] || [ "$status" -lt 200 ] || [ "$status" -ge 300 ]; then
    rm -f "$response_file"
    return 1
  fi
  cat "$response_file"
  rm -f "$response_file"
}

webui_api() {
  local method="$1" path="$2" body="${3:-}"
  local url="${WEBUI_URL%/}${path}"
  local curl_args=(--noproxy '*' --max-time "$TIMEOUT" -sS -X "$method" -H 'Accept: application/json')
  local cookie_jar=""
  clean_proxy_env
  if [ -n "$WEBUI_TOKEN" ]; then
    curl_args+=(-H "Authorization: Bearer ${WEBUI_TOKEN}")
  elif [ -n "$WEBUI_PASSWORD" ]; then
    cookie_jar="$(mktemp -t epctl-webui-cookie.XXXXXX)"
    local auth_code
    auth_code="$(printf '{"password":"%s"}' "$WEBUI_PASSWORD" | curl --noproxy '*' --max-time "$TIMEOUT" -sS -o /dev/null -w '%{http_code}' -c "$cookie_jar" -H 'Content-Type: application/json' -X POST --data-binary @- "${WEBUI_URL%/}/api/auth" || true)"
    if [ "$auth_code" != "200" ]; then
      echo "[ERROR] WebUI authentication failed HTTP=${auth_code:-000}" >&2
      rm -f "$cookie_jar"
      exit 1
    fi
    curl_args+=(-b "$cookie_jar")
  fi
  if [ -n "$body" ]; then
    curl_args+=(-H 'Content-Type: application/json' --data-binary "$body")
  fi
  local response_file status
  response_file="$(mktemp -t epctl-webui-response.XXXXXX)"
  status="$(curl "${curl_args[@]}" -o "$response_file" -w '%{http_code}' "$url" || true)"
  [ -z "$cookie_jar" ] || rm -f "$cookie_jar"
  if ! [[ "$status" =~ ^[0-9]+$ ]] || [ "$status" -lt 200 ] || [ "$status" -ge 300 ]; then
    echo "[ERROR] WebUI API ${method} ${path} failed HTTP=${status:-000} url=$url" >&2
    cat "$response_file" >&2 || true
    rm -f "$response_file"
    exit 1
  fi
  json_pretty <"$response_file"
  rm -f "$response_file"
}

normalize_path() {
  local path="$1"
  if command -v realpath >/dev/null 2>&1; then
    realpath -m -- "$path"
  else
    case "$path" in /*) echo "$path" ;; *) echo "$PWD/$path" ;; esac
  fi
}

arg_matches_path() {
  local arg="$1" expected="$2"
  [ -n "$arg" ] && [ -n "$expected" ] || return 1
  local arg_abs expected_abs
  arg_abs="$(normalize_path "$arg")"
  expected_abs="$(normalize_path "$expected")"
  [ "$arg" = "$expected" ] || [ "$arg_abs" = "$expected_abs" ]
}

pid_matches_profile() {
  local pid="$1"
  [ -n "$pid" ] || return 1
  kill -0 "$pid" 2>/dev/null || return 1
  local arg prev="" seen_bin=0 seen_config=0 cfg_arg
  while IFS= read -r -d '' arg; do
    [ -n "$arg" ] || continue
    if arg_matches_path "$arg" "$BIN"; then
      seen_bin=1
    fi
    if [ "$prev" = "--config" ]; then
      if arg_matches_path "$arg" "$CONFIG_FILE"; then
        seen_config=1
      fi
    fi
    case "$arg" in
      --config)
        ;;
      --config=*)
        cfg_arg="${arg#--config=}"
        if arg_matches_path "$cfg_arg" "$CONFIG_FILE"; then
          seen_config=1
        fi
        ;;
    esac
    prev="$arg"
  done <"$EPCTL_PROC_ROOT/$pid/cmdline"
  [ "$seen_bin" = "1" ] && [ "$seen_config" = "1" ]
}

is_running() {
  if [ -f "$PID_FILE" ]; then
    local pid
    pid="$(cat "$PID_FILE" 2>/dev/null || true)"
    if pid_matches_profile "$pid"; then return 0; fi
  fi
  [ -n "$(find_service_pids | head -n 1)" ]
}

running_pids() {
  local pids=""
  if [ -f "$PID_FILE" ]; then
    local pid
    pid="$(cat "$PID_FILE" 2>/dev/null || true)"
    if pid_matches_profile "$pid"; then
      pids="$pid"
    fi
  fi
  {
    [ -n "$pids" ] && printf '%s\n' "$pids"
    find_service_pids
  } | sort -u | sed '/^$/d'
}

primary_pid() {
  running_pids | head -n 1
}

sync_pid_file() {
  local pid
  pid="$(primary_pid || true)"
  if [ -n "$pid" ]; then
    echo "$pid" >"$PID_FILE"
  else
    rm -f "$PID_FILE"
  fi
}

display_pid() {
  local pid
  pid="$(primary_pid || true)"
  if [ -n "$pid" ]; then
    echo "$pid"
  elif [ -f "$PID_FILE" ]; then
    cat "$PID_FILE"
  fi
}

pid_file_value() {
  if [ -f "$PID_FILE" ]; then
    cat "$PID_FILE" 2>/dev/null || true
  fi
}

webui_http_code() {
  curl --noproxy '*' --max-time 3 -s -o /dev/null -w '%{http_code}' "${WEBUI_URL%/}" || true
}

find_service_pids() {
  local f pid
  for f in "$EPCTL_PROC_ROOT"/[0-9]*/cmdline; do
    [ -r "$f" ] || continue
    pid="${f#"$EPCTL_PROC_ROOT"/}"; pid="${pid%/cmdline}"
    if pid_matches_profile "$pid"; then
      echo "$pid"
    fi
  done
}

wait_for_webui() {
  local deadline=$((SECONDS + START_TIMEOUT)) code
  while [ "$SECONDS" -lt "$deadline" ]; do
    code="$(curl --noproxy '*' --max-time 2 -s -o /dev/null -w '%{http_code}' "${WEBUI_URL%/}" || true)"
    if [ "$code" = "200" ]; then
      echo "[OK] WebUI ready: $WEBUI_URL"
      return 0
    fi
    sleep 1
  done
  echo "[WARN] WebUI not ready after ${START_TIMEOUT}s: $WEBUI_URL"
  return 1
}

tcp_listening() {
  local host="$1" port="$2"
  [ -n "$host" ] && [ -n "$port" ] || return 1
  (echo >"/dev/tcp/${host}/${port}") >/dev/null 2>&1
}

node_available_count() {
  local json
  json="$(curl --noproxy '*' --max-time 3 -sS "${WEBUI_URL%/}/api/nodes?summary_only=true" 2>/dev/null || true)"
  if command -v jq >/dev/null 2>&1 && [ -n "$json" ]; then
    echo "$json" | jq -r '(.available // ([.nodes[]? | select(.available==true)] | length) // 0)' 2>/dev/null || echo 0
  else
    echo "$json" | python3 -c 'import json,sys; data=json.load(sys.stdin); print(data.get("available", 0))' 2>/dev/null || echo 0
  fi
}

wait_for_service_ready() {
  local deadline=$((SECONDS + START_TIMEOUT)) code available min_available
  local clash_listen clash_host clash_port
  min_available="${EP_READY_MIN_AVAILABLE:-0}"
  clash_listen="$(cfg_value management clash_api_listen || true)"
  clash_host="$(configured_host "${clash_listen:-127.0.0.1:0}")"
  clash_port="$(configured_listen_port "${clash_listen:-127.0.0.1:0}")"
  while [ "$SECONDS" -lt "$deadline" ]; do
    code="$(curl --noproxy '*' --max-time 2 -s -o /dev/null -w '%{http_code}' "${WEBUI_URL%/}" || true)"
    if [ "$code" = "200" ]; then
      if [ -z "$clash_listen" ] || tcp_listening "$clash_host" "$clash_port"; then
        available="$(node_available_count)"
        if [ "$min_available" != "0" ] && [[ "$available" =~ ^[0-9]+$ ]] && [ "$available" -lt "$min_available" ]; then
          echo "[WARN] node availability below threshold: available=${available:-unknown} min_available=$min_available"
        fi
        echo "[OK] service ready: webui=$WEBUI_URL clash=${clash_listen:-n/a} available=${available:-unknown}"
        return 0
      fi
    fi
    sleep 1
  done
  available="$(node_available_count)"
  echo "[WARN] service control plane not ready after ${START_TIMEOUT}s: webui=$WEBUI_URL clash=${clash_listen:-n/a} available=${available:-unknown}"
  return 1
}

build_service_to() {
  local out="$1"
  [ -n "$out" ] || {
    echo "[ERROR] build output path is empty" >&2
    return 1
  }
  if [ "$EP_PROFILE" = "prod" ] && [ "$out" = "./easy_proxies_local" ]; then
    out="$ROOT_DIR/easy_proxies_local"
  fi
  echo "[INFO] building $out"
  (cd "$ROOT_DIR" && GOCACHE="${GOCACHE:-/tmp/easy-proxies-go-build}" go build -tags "$BUILD_TAGS" -o "$out" ./cmd/easy_proxies)
  echo "[OK] built $out"
}

build_service() {
  build_service_to "$BIN"
}

write_isolated_config() {
  local source_config="${SOURCE_CONFIG:-}"
  local cache_dir="/tmp/.cache/easy-proxies-isolated"
  local management_password_json
  local refresh=false probe='http://127.0.0.1:1/' subscriptions='' sources=''
  local nodes=$'\n  - name: isolated-fixture\n    uri: socks5://127.0.0.1:1'
  local nodes_file=''
  if [ -n "$source_config" ]; then
    if [ ! -r "$source_config" ]; then
      printf '[ERROR] SOURCE_CONFIG is not readable\n' >&2
      return 1
    fi
    refresh=true
    probe='http://cp.cloudflare.com/generate_204'
    nodes=' []'
    nodes_file='nodes_file: /tmp/easy_proxies_isolated_nodes.txt'
    subscriptions="$(awk '/^subscriptions:/ {copying=1; next} /^[^[:space:]]/ {copying=0} copying && /^[[:space:]]*-/ {print}' "$source_config")"
    sources="$(awk '/^free_proxy_sources:/ {copying=1; next} /^[^[:space:]]/ {copying=0} copying {print}' "$source_config")"
    mkdir -p "$cache_dir"
  fi
  management_password_json="$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$WEBUI_PASSWORD")"
  cat >"$CONFIG_FILE" <<EOF
mode: hybrid
listener:
  address: 127.0.0.1
  port: 12340
  username: user
  password: pass
multi_port:
  address: 127.0.0.1
  base_port: 30000
  username: user
  password: pass
android_proxy:
  enabled: true
  listen: 127.0.0.1
  base_port: 30150
pool:
  mode: balance
  failure_threshold: 3
  blacklist_duration: 24h0m0s
management:
  enabled: true
  listen: 127.0.0.1:19093
  clash_api_listen: 127.0.0.1:19094
  probe_target: $probe
  password: $management_password_json
subscription_refresh:
  enabled: $refresh
  interval: 1h0m0s
  timeout: 30s
  health_check_timeout: 1m0s
  drain_timeout: 30s
  min_available_nodes: 1
quality_check:
  enabled: false
  interval: 1h0m0s
  region: all
  count: 500
  include_unavailable: false
  retry_failed: true
  cloudflare_timeout: 3s
  cloudflare_concurrency: 32
geoip:
  enabled: false
  database_path: ./GeoLite2-Country.mmdb
  listen: 127.0.0.1
  port: 12341
  auto_update_enabled: false
  auto_update_interval: 24h0m0s
log:
  output: stdout
  file: /tmp/easy_proxies_isolated-inner.log
  max_size: 200
  max_backups: 2
  max_age: 3
  compress: false
nodes:$nodes
$nodes_file
subscriptions:
$subscriptions
free_proxy_cache:
  enabled: $refresh
  path: $cache_dir/free-proxies.txt
  refresh_on_start: false
  auto_reload: true
  workers: 8
  max_age: 6h
free_proxy_max_nodes: 0
free_proxy_filter:
  enabled: $refresh
  min_tier: http_basic
  workers: 200
  timeout: 2s
  max_candidates: 0
  max_probe_candidates: 12000
  probes:
    http: http://cp.cloudflare.com/generate_204
    https: https://example.com/
free_proxy_sources:
$sources
external_ip: ""
log_level: info
skip_cert_verify: false
upstream_proxy: ""
EOF
  if [ -n "$source_config" ] && [ -z "$subscriptions" ] && [ -z "$sources" ]; then
    echo '[WARN] no subscriptions or free sources found in SOURCE_CONFIG'
  fi
  echo "[OK] wrote isolated config: $CONFIG_FILE"
}

ensure_isolated_config_defaults() {
  [ "$EP_PROFILE" = "isolated" ] || return 0
  [ -f "$CONFIG_FILE" ] || return 0
  local tmp changed
  tmp="$(mktemp)"
  changed=0
  awk '
    BEGIN { in_filter=0 }
    /^free_proxy_filter:/ { in_filter=1; print; next }
    in_filter && /^[^[:space:]]/ { in_filter=0 }
    in_filter && /^[[:space:]]*min_tier:[[:space:]]*simple_web[[:space:]]*$/ {
      sub(/simple_web/, "http_basic")
      changed=1
      print
      next
    }
    in_filter && /^[[:space:]]*timeout:[[:space:]]*500ms[[:space:]]*$/ {
      sub(/500ms/, "2s")
      changed=1
      print
      next
    }
    in_filter && /^[[:space:]]*max_probe_candidates:/ { has_probe_budget=1 }
    in_filter && /^[[:space:]]*probes:/ && !has_probe_budget {
      indent=$0
      sub(/probes:.*/, "", indent)
      print indent "max_probe_candidates: 12000"
      changed=1
      has_probe_budget=1
      print
      next
    }
    { print }
    END { if (changed) exit 42 }
  ' "$CONFIG_FILE" >"$tmp" || {
    local code=$?
    if [ "$code" -eq 42 ]; then
      changed=1
    else
      rm -f "$tmp"
      return "$code"
    fi
  }
  if [ "$changed" = "1" ]; then
    mv "$tmp" "$CONFIG_FILE"
    echo "[OK] migrated isolated free proxy defaults: min_tier=http_basic timeout=2s"
  else
    rm -f "$tmp"
  fi
}



listener_line_owned_by_current_profile() {
  local line="$1" pid
  while IFS= read -r pid; do
    [ -n "$pid" ] || continue
    if pid_matches_profile "$pid"; then
      return 0
    fi
  done < <(printf '%s\n' "$line" | grep -oE 'pid=[0-9]+' | cut -d= -f2 | sort -u || true)
  return 1
}

listener_line_owner_label() {
  local line="$1" pids
  pids="$(printf '%s\n' "$line" | grep -oE 'pid=[0-9]+' | cut -d= -f2 | sort -u | paste -sd, - || true)"
  if [ -z "$pids" ]; then
    echo "unknown-no-pid line=${line}"
  else
    echo "pid=${pids} line=${line}"
  fi
}

port_listener_lines() {
  local port="$1"
  if command -v ss >/dev/null 2>&1; then
    ss -H -ltnp 2>/dev/null | awk -v port=":${port}" '$4 ~ port"$" {print}'
  fi
}

preflight_ports() {
  local preflight_web_host preflight_web_port
  local preflight_clash_listen preflight_clash_host preflight_clash_port
  local preflight_listener_host preflight_listener_port
  local preflight_multi_host preflight_multi_base
  local preflight_android_host preflight_android_base

  preflight_web_host="$(configured_host "$WEBUI_URL")"
  preflight_web_port="$(webui_port)"
  preflight_clash_listen="$(cfg_value management clash_api_listen || true)"
  preflight_listener_host="$(cfg_value listener address || true)"
  preflight_listener_port="$(configured_port listener port 2323)"
  preflight_multi_host="$(cfg_value multi_port address || true)"
  preflight_multi_base="$(configured_port multi_port base_port 24000)"
  preflight_android_host="$(cfg_value android_proxy listen || true)"
  preflight_android_base="$(configured_port android_proxy base_port 13001)"

  printf 'webui\t%s\t%s\n' "${preflight_web_host:-127.0.0.1}" "$preflight_web_port"
  if [ -n "$preflight_clash_listen" ]; then
    preflight_clash_host="$(configured_host "$preflight_clash_listen")"
    preflight_clash_port="$(configured_listen_port "$preflight_clash_listen")"
    printf 'clash\t%s\t%s\n' "${preflight_clash_host:-127.0.0.1}" "$preflight_clash_port"
  fi
  printf 'listener\t%s\t%s\n' "${preflight_listener_host:-127.0.0.1}" "$preflight_listener_port"
  printf 'multi_base\t%s\t%s\n' "${preflight_multi_host:-127.0.0.1}" "$preflight_multi_base"
  printf 'android_base\t%s\t%s\n' "${preflight_android_host:-127.0.0.1}" "$preflight_android_base"
}

status_ports() {
  local status_geo_host status_geo_port
  preflight_ports
  status_geo_host="$(cfg_value geoip listen || true)"
  status_geo_port="$(configured_port geoip port 1221)"
  printf 'geoip\t%s\t%s\n' "${status_geo_host:-127.0.0.1}" "$status_geo_port"
}

preflight_ports_available() {
  local label host port lines line conflict=0
  while IFS=$'\t' read -r label host port; do
    [ -n "$port" ] || continue
    lines="$(port_listener_lines "$port" || true)"
    if [ -z "$lines" ]; then
      continue
    fi
    local owned_by_profile=0
    while IFS= read -r line; do
      [ -n "$line" ] || continue
      if listener_line_owned_by_current_profile "$line"; then
        owned_by_profile=1
      else
        echo "[ERROR] port conflict before start: profile=$EP_PROFILE label=$label address=${host}:${port} owner=$(listener_line_owner_label "$line")" >&2
        conflict=1
      fi
    done <<<"$lines"
    if [ "$owned_by_profile" = "1" ] && [ "$conflict" = "0" ]; then
      echo "[INFO] port preflight: ${label} ${host}:${port} owned by current profile"
    fi
  done < <(preflight_ports)
  if [ "$conflict" = "1" ]; then
    echo "[ERROR] aborting start because one or more required ports are already listening and are not owned by the current visible profile instance" >&2
    return 1
  fi
}

port_status_label() {
  local port="$1" lines="$2" line saw_unknown=0 saw_other=0 saw_current=0
  if [ -z "$lines" ]; then
    echo "free"
    return
  fi
  while IFS= read -r line; do
    [ -n "$line" ] || continue
    if listener_line_owned_by_current_profile "$line"; then
      saw_current=1
    elif printf '%s\n' "$line" | grep -qE 'pid=[0-9]+'; then
      saw_other=1
    else
      saw_unknown=1
    fi
  done <<<"$lines"
  if [ "$saw_other" = "1" ]; then
    echo "other-owner"
  elif [ "$saw_unknown" = "1" ]; then
    echo "unknown-owner"
  elif [ "$saw_current" = "1" ]; then
    echo "current-profile"
  else
    echo "free"
  fi
}

print_port_status_summary() {
  local label host port lines status owner
  echo "Port status (key ports):"
  while IFS=$'\t' read -r label host port; do
    [ -n "$port" ] || continue
    lines="$(port_listener_lines "$port" || true)"
    status="$(port_status_label "$port" "$lines")"
    owner=""
    if [ -n "$lines" ]; then
      owner="$(printf '%s\n' "$lines" | while IFS= read -r line; do [ -n "$line" ] && listener_line_owner_label "$line"; done | paste -sd ';' -)"
    fi
    printf '%s %s:%s %s' "$label" "${host:-127.0.0.1}" "$port" "$status"
    [ -z "$owner" ] || printf ' owner=%s' "$owner"
    printf '\n'
  done < <(status_ports)
}

run_service_foreground() {
  if [ ! -f "$CONFIG_FILE" ] && [ "$EP_PROFILE" = "isolated" ]; then
    write_isolated_config
  fi
  ensure_isolated_config_defaults
  if [ ! -x "$BIN" ]; then
    echo "[ERROR] binary not executable: $BIN"
    echo "Build first: ./epctl.sh service:build"
    exit 1
  fi
  if [ "${EP_KEEP_PROXY_ENV:-0}" != "1" ]; then
    clean_proxy_env
  fi
  echo "[INFO] running foreground profile=$EP_PROFILE bin=$BIN config=$CONFIG_FILE"
  exec "$BIN" --config "$CONFIG_FILE"
}

start_service() {
  if is_running; then
    sync_pid_file
    echo "[OK] already running, profile=$EP_PROFILE pid=$(display_pid)"
    return
  fi
  if [ ! -f "$CONFIG_FILE" ] && [ "$EP_PROFILE" = "isolated" ]; then
    write_isolated_config
  fi
  ensure_isolated_config_defaults
  if [ ! -x "$BIN" ]; then
    echo "[ERROR] binary not executable: $BIN"
    echo "Build first: ./epctl.sh service:build"
    exit 1
  fi
  preflight_ports_available
  if [ "${EP_KEEP_PROXY_ENV:-0}" != "1" ]; then
    clean_proxy_env
  fi
  mkdir -p "$(dirname "$LOG_FILE")" "$(dirname "$PID_FILE")"
  echo "[INFO] starting profile=$EP_PROFILE bin=$BIN config=$CONFIG_FILE log=$LOG_FILE"
  setsid "$BIN" --config "$CONFIG_FILE" >"$LOG_FILE" 2>&1 < /dev/null &
  echo $! >"$PID_FILE"
  sleep 1
  if is_running; then
    sync_pid_file
    echo "[OK] started, pid=$(display_pid)"
    if ! wait_for_service_ready; then
      echo "[ERROR] service process started but control plane is not ready; pid=$(display_pid) log=$LOG_FILE" >&2
      exit 1
    fi
  else
    echo "[ERROR] failed to start, see $LOG_FILE"
    tail -n 80 "$LOG_FILE" 2>/dev/null || true
    rm -f "$PID_FILE"
    exit 1
  fi
}

alive_pids() {
  local pids="$*" alive="" pid
  for pid in $pids; do
    if kill -0 "$pid" 2>/dev/null; then
      alive="$alive $pid"
    fi
  done
  echo "$alive"
}

wait_until_stopped() {
  local wait_seconds="$1" pids="$2" deadline alive
  deadline=$((SECONDS + wait_seconds))
  while [ "$SECONDS" -lt "$deadline" ]; do
    alive="$(alive_pids "$pids")"
    if [ -z "$alive" ]; then
      return 0
    fi
    sleep 1
  done
  alive="$(alive_pids "$pids")"
  [ -z "$alive" ]
}

stop_service() {
  local pids alive
  pids="$(find_service_pids | sort -u || true)"
  if [ -z "$pids" ]; then
    local web pid_file
    web="$(webui_http_code)"
    pid_file="$(pid_file_value)"
    if [ "$web" = "200" ]; then
      echo "[ERROR] WebUI is still reachable but no matching process is visible from this environment, profile=$EP_PROFILE" >&2
      [ -z "$pid_file" ] || echo "[ERROR] PID file still points to pid=$pid_file; retry outside the sandbox or with elevated permissions" >&2
      return 1
    fi
    echo "[OK] not running, profile=$EP_PROFILE"
    rm -f "$PID_FILE"
    return
  fi
  echo "[INFO] stopping profile=$EP_PROFILE pids=$(echo "$pids" | tr '\n' ' ')"
  for pid in $pids; do kill "$pid" 2>/dev/null || true; done
  if wait_until_stopped "$STOP_TIMEOUT" "$pids"; then
    rm -f "$PID_FILE"
    echo "[OK] stopped"
    return
  fi

  alive="$(alive_pids "$pids")"
  echo "[WARN] graceful stop timed out after ${STOP_TIMEOUT}s, killing:${alive}"
  for pid in $alive; do kill -KILL "$pid" 2>/dev/null || true; done
  if wait_until_stopped "$KILL_TIMEOUT" "$alive"; then
    rm -f "$PID_FILE"
    echo "[OK] stopped after kill"
    return
  fi

  echo "[ERROR] still running after kill:$(alive_pids "$alive")" >&2
  exit 1
}

restart_service() {
  local tmp_bin="${BIN}.next.$$"
  rm -f "$tmp_bin"
  build_service_to "$tmp_bin"
  if ! stop_service; then
    rm -f "$tmp_bin"
    return 1
  fi
  mv "$tmp_bin" "$BIN"
  chmod +x "$BIN" 2>/dev/null || true
  start_service
}

status_service() {
  clean_proxy_env
  local web node_json settings_json refresh_status_json pids pid_file
  web="$(webui_http_code)"
  echo "Profile: $EP_PROFILE"
  echo "Config:  $CONFIG_FILE"
  echo "Binary:  $BIN"
  echo "PIDFile: $PID_FILE"
  echo "Log:     $LOG_FILE"
  echo "WebUI:   ${web:-000} ${WEBUI_URL}"
  pids="$(find_service_pids | sort -u || true)"
  if [ -n "$pids" ]; then
    echo "Process: running pid=$(echo "$pids" | tr '\n' ' ')"
  elif [ "$web" = "200" ]; then
    pid_file="$(pid_file_value)"
    if [ -n "$pid_file" ]; then
      echo "Process: running via WebUI, pid file=$pid_file (process not visible from this environment)"
    else
      echo "Process: running, detected by WebUI only"
    fi
  else
    pid_file="$(pid_file_value)"
    if [ -n "$pid_file" ]; then
      echo "Process: not found, stale/unverified pid file=$pid_file"
    else
      echo "Process: not found"
    fi
  fi
  echo
  print_port_status_summary
  echo
  if [ "$web" = "200" ]; then
    node_json="$(webui_api_optional GET "/api/nodes?summary_only=true&availability=all" || true)"
    if command -v jq >/dev/null 2>&1 && [ -n "$node_json" ]; then
      echo "$node_json" | jq '{total_nodes, visible_nodes:(.total_filtered // .visible_nodes // .total_nodes // ((.nodes // [])|length)), available:(.available // ([.nodes[]? | select(.available==true)] | length)), source_stats, region_stats, port_range:(.port_range // (([(.nodes // [])[].port? // empty] | sort) as $p | if ($p|length)>0 then {first:$p[0], last:$p[-1]} else null end))}' || true
    elif [ -n "$node_json" ]; then
      echo "$node_json"
    else
      echo "WebUI API summary unavailable; set WEBUI_TOKEN or WEBUI_PASSWORD for authenticated status details."
    fi
    settings_json="$(webui_api_optional GET "/api/settings" || true)"
    refresh_status_json="$(webui_api_optional GET "/api/free-proxy/refresh/status" || true)"
    if command -v jq >/dev/null 2>&1 && [ -n "$settings_json" ]; then
      echo
      echo "Settings summary:"
      local settings_file refresh_status_file
      settings_file="$(mktemp -t epctl-settings.XXXXXX)"
      refresh_status_file="$(mktemp -t epctl-free-refresh.XXXXXX)"
      printf '%s' "$settings_json" >"$settings_file"
      if [ -n "$refresh_status_json" ]; then
        printf '%s' "$refresh_status_json" >"$refresh_status_file"
      else
        printf '{}' >"$refresh_status_file"
      fi
      jq -s '
        .[0] + {free_proxy_refresh_status: (.[1] // {})} |
        {
          subscriptions:(.subscriptions // [] | length),
          free_proxy_sources:(.free_proxy_sources // [] | length),
          free_proxy_enabled_sources:([(.free_proxy_sources // [])[]? | select(.enabled != false)] | length),
          free_proxy_cache_enabled:(.free_proxy_cache.enabled // false),
          free_proxy_cache_nodes:(.free_proxy_refresh_status.cache_node_count // null),
          free_proxy_cache_fresh:(.free_proxy_refresh_status.cache_fresh // null),
          free_proxy_cache,
          free_proxy_max_nodes
        }' "$settings_file" "$refresh_status_file" 2>/dev/null || true
      rm -f "$settings_file" "$refresh_status_file"
    elif [ -z "$node_json" ]; then
      true
    else
      echo
      echo "Settings summary unavailable; set WEBUI_TOKEN or WEBUI_PASSWORD."
    fi
  fi
}

show_logs() {
  local lines="${1:-120}"
  if [ ! -f "$LOG_FILE" ]; then
    echo "[WARN] log file not found: $LOG_FILE"
    return
  fi
  tail -n "$lines" "$LOG_FILE"
}

test_region() {
  local region="${1:-jp}" port code
  port="$(region_port "$region")"
  clean_proxy_env
  for attempt in $(seq 1 "$RETRIES"); do
    code="$(curl --noproxy '*' --max-time "$TIMEOUT" -s -o /dev/null -w '%{http_code}' -x "http://127.0.0.1:${port}" "$TEST_URL" || true)"
    if [ "$code" = "204" ] || [ "$code" = "200" ]; then
      echo "[OK] $region :$port HTTP=$code attempt=$attempt"
      return
    fi
    echo "[WARN] $region :$port HTTP=${code:-000} attempt=$attempt/$RETRIES"
    sleep 1
  done
  echo "[FAIL] $region :$port HTTP=${code:-000}"
  exit 1
}

reputation_check() {
  local region="${1:-}" count="${2:-10}"
  [ -n "$region" ] || { echo "[ERROR] Usage: ./epctl.sh reputation:check <region>" >&2; exit 2; }
  region_port "$region" >/dev/null
  webui_api GET "/api/reputation/check?region=${region}&mode=multi-port&count=${count}"
}

proxy_routes() {
  local gateway="${1:-192.168.8.1}" protocols="${2:-hysteria2,hy2,anytls}" json json_file
  json="$(webui_api_optional GET "/api/nodes?availability=all&page_size=5000" || true)"
  if [ -z "$json" ]; then
    echo "[ERROR] WebUI nodes API unavailable; set WEBUI_TOKEN or WEBUI_PASSWORD if authentication is enabled." >&2
    exit 1
  fi
  json_file="$(mktemp -t epctl-proxy-routes-nodes.XXXXXX)"
  printf '%s' "$json" >"$json_file"
  python3 - "$gateway" "$json_file" "$protocols" <<'PY'
import json
import socket
import sys
from urllib.parse import urlparse

gateway = sys.argv[1]
json_file = sys.argv[2]
protocols = {item.strip().lower() for item in sys.argv[3].split(",") if item.strip()}
with open(json_file, "r", encoding="utf-8") as fh:
    data = json.load(fh)
nodes = data.get("nodes") or []
hosts = []
seen_hosts = set()
for node in nodes:
    uri = str(node.get("uri") or "")
    parsed = urlparse(uri)
    if parsed.scheme.lower() not in protocols:
        continue
    host = parsed.hostname
    if not host or host in seen_hosts:
        continue
    seen_hosts.add(host)
    hosts.append((host, parsed.scheme.lower()))

if not hosts:
    print(f"# No hosts found for protocols: {', '.join(sorted(protocols))}")
    sys.exit(0)

print("# Run the following in an elevated Windows PowerShell/CMD if direct traffic still enters Mihomo TUN.")
print("# Commands are printed only; epctl does not modify system routes.")
for host, scheme in hosts:
    try:
        infos = socket.getaddrinfo(host, None, socket.AF_INET, socket.SOCK_STREAM)
    except OSError as exc:
        print(f"# {scheme} {host}: DNS lookup failed: {exc}")
        continue
    ips = sorted({info[4][0] for info in infos})
    if not ips:
        print(f"# {scheme} {host}: no IPv4 addresses found")
        continue
    print(f"# {scheme} {host}")
    for ip in ips:
        print(f"route -p add {ip} mask 255.255.255.255 {gateway} metric 1")
PY
  rm -f "$json_file"
}

hy2_routes() {
  proxy_routes "${1:-192.168.8.1}" "hysteria2,hy2"
}

reputation_cache() { webui_api GET "/api/reputation/cache"; }

cf_check() {
  local region="${1:-}" count="${2:-10}"
  [ -n "$region" ] || { echo "[ERROR] Usage: ./epctl.sh cf:check <region> [count]" >&2; exit 2; }
  region_port "$region" >/dev/null
  webui_api GET "/api/cloudflare/check?region=${region}&mode=multi-port&count=${count}"
}

cf_check_all() {
  local region="${1:-all}"
  region_port "$region" >/dev/null
  webui_api GET "/api/cloudflare/check?region=${region}&mode=multi-port&count=500&include_unavailable=true"
}

cf_cache() { webui_api GET "/api/cloudflare/cache"; }

adb_set() {
  local region="${1:-jp}" port
  port="$(region_port "$region")"
  adb -s "$ADB_SERIAL" reverse "tcp:${port}" "tcp:${port}"
  adb -s "$ADB_SERIAL" shell settings put global http_proxy "127.0.0.1:${port}"
  adb -s "$ADB_SERIAL" shell settings put global global_http_proxy_host 127.0.0.1
  adb -s "$ADB_SERIAL" shell settings put global global_http_proxy_port "$port"
  echo "[OK] adb proxy set: $region 127.0.0.1:$port"
  adb_status
}

adb_clear() {
  adb -s "$ADB_SERIAL" shell settings put global http_proxy :0 || true
  adb -s "$ADB_SERIAL" shell settings delete global http_proxy || true
  adb -s "$ADB_SERIAL" shell settings delete global global_http_proxy_host || true
  adb -s "$ADB_SERIAL" shell settings delete global global_http_proxy_port || true
  echo "[OK] adb proxy cleared"
}

adb_status() {
  adb -s "$ADB_SERIAL" reverse --list || true
  adb -s "$ADB_SERIAL" shell settings list global | grep -E 'proxy|http_proxy' || true
}

web_dev() { (cd web && pnpm run dev); }
web_typecheck() { (cd web && PNPM_STORE_DIR="${PNPM_STORE_DIR:-/tmp/easy_proxies-pnpm-store}" pnpm run typecheck); }
web_build() { (cd web && PNPM_STORE_DIR="${PNPM_STORE_DIR:-/tmp/easy_proxies-pnpm-store}" pnpm run build); }

if [ "${EPCTL_LIB_ONLY:-0}" = "1" ]; then
  if (return 0 2>/dev/null); then
    return 0
  fi
  exit 0
fi

cmd="${1:-}"
case "$cmd" in
  service:start|start) start_service ;;
  service:stop|stop) stop_service ;;
  service:restart|restart) restart_service ;;
  container:deploy) shift; "$ROOT_DIR/scripts/deploy_main_container.sh" "$@" ;;
  service:status|status) status_service ;;
  service:build|build) build_service ;;
  isolated:config|service:isolated:config) EP_PROFILE=isolated; write_isolated_config ;;
  isolated:build|service:isolated:build) EP_PROFILE=isolated; build_service ;;
  isolated:start|service:isolated:start) start_service ;;
  isolated:run|service:isolated:run) EP_PROFILE=isolated; run_service_foreground ;;
  isolated:stop|service:isolated:stop) stop_service ;;
  isolated:restart|service:isolated:restart) restart_service ;;
  isolated:status|service:isolated:status) status_service ;;
  isolated:logs) show_logs "${2:-120}" ;;
  isolated:logs-follow) tail -f "$LOG_FILE" ;;
  logs:tail|logs) show_logs "${2:-120}" ;;
  logs:follow|logs-follow) tail -f "$LOG_FILE" ;;
  proxy:test|test) test_region "${2:-jp}" ;;
  proxy:regions|regions) show_regions ;;
  proxy:routes) proxy_routes "${2:-192.168.8.1}" "${3:-hysteria2,hy2,anytls}" ;;
  hy2:routes) hy2_routes "${2:-192.168.8.1}" ;;
  reputation:check) reputation_check "${2:-}" "${3:-10}" ;;
  reputation:cache) reputation_cache ;;
  cf:check) cf_check "${2:-}" "${3:-10}" ;;
  cf:check-all) cf_check_all "${2:-all}" ;;
  cf:cache) cf_cache ;;
  web:dev) web_dev ;;
  web:typecheck) web_typecheck ;;
  web:build) web_build ;;
  adb:set|adb-set) adb_set "${2:-jp}" ;;
  adb:clear|adb-clear) adb_clear ;;
  adb:status|adb-status) adb_status ;;
  help|-h|--help|"") usage ;;
  *) echo "[ERROR] Unknown command: $cmd"; usage; exit 2 ;;
esac
