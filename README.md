# Easy Proxies

[简体中文](README_ZH.md)

> A sing-box based proxy pool manager -- aggregate many upstream proxy nodes into one stable, health-checked, load-balanced local proxy endpoint.

## Features

- **Three runtime modes**: `pool` (single-port load balancing), `multi-port` (one port per node), and `hybrid` (both simultaneously)
- **Wide protocol support**: VLESS, VMess, Trojan, Shadowsocks, Hysteria2, TUIC, AnyTLS, SOCKS5, HTTP/HTTPS
- **Automatic health checking** with configurable failure thresholds and blacklist duration, plus manual blacklist/release from the dashboard
- **GeoIP region routing**: classify nodes by country and route traffic through a specific region via a dedicated HTTP proxy endpoint
- **Multiple node sources**: inline config, `nodes.txt` file, or subscription URLs (Base64, plain text, Clash YAML)
- **Subscription auto-refresh with hot-reload**: periodically fetches subscription updates and reloads without restart
- **WebUI dashboard**: real-time node status, traffic charts, diagnostics, log console, and full settings management
- **Management API**: RESTful endpoints for node CRUD, probing, blacklisting, subscription management, and config reload
- **Configurable DNS resolver** with fallback servers and IPv4/IPv6 strategy control
- **Log rotation**: size-based rotation with configurable backup count, age, and compression
- **Multi-platform Docker**: supports amd64 and arm64 with host networking

## Quick Start

### 1. Prepare Configuration

```bash
cp config.example.yaml config.yaml
touch nodes.txt
```

Edit `config.yaml` and add your proxy nodes (inline nodes, `nodes.txt` file, or subscription URLs).

> **Important**: `config.yaml` and `nodes.txt` MUST exist as files before starting the Docker container. If they don't exist, Docker will create them as directories, causing startup failure. Use `start.sh` to avoid this issue.

### 2. Run with Docker (Recommended)

```bash
./start.sh
# or manually:
docker compose up -d
```

### 3. Run from Source

```bash
go run ./cmd/easy_proxies --config config.yaml
```

### 4. Access WebUI

Open `http://localhost:9091` in your browser.

## Configuration

### Runtime Modes

| Mode | Description |
|------|-------------|
| `pool` | Single port proxy pool. All nodes share one port with load balancing |
| `multi-port` | One local port per node for direct access |
| `hybrid` | Both pool + multi-port simultaneously |

### Pool Scheduling

| Algorithm | Description |
|-----------|-------------|
| `sequential` | Round-robin through healthy nodes |
| `random` | Random node selection |
| `balance` | Least-connections balancing |

### Minimal Config Example

```yaml
mode: pool

listener:
  address: 0.0.0.0
  port: 2323
  username: user
  password: pass

pool:
  mode: sequential    # sequential / random / balance
  failure_threshold: 3
  blacklist_duration: 24h

management:
  enabled: true
  listen: 0.0.0.0:9091
  probe_target: http://cp.cloudflare.com/generate_204
  password: ""

dns:
  server: 223.5.5.5
  port: 53
  strategy: prefer_ipv4

nodes_file: nodes.txt
```

### Full Config Reference

See [config.example.yaml](config.example.yaml) for the full documented configuration with all available options.

## GeoIP Region Routing

### Overview

When GeoIP is enabled, Easy Proxies automatically classifies your proxy nodes by geographic region and provides a separate HTTP proxy endpoint that lets you route traffic through nodes in a specific country/region.

### Supported Regions

| Code | Region |
|------|--------|
| `jp` | Japan 🇯🇵 |
| `kr` | South Korea 🇰🇷 |
| `us` | United States 🇺🇸 |
| `hk` | Hong Kong 🇭🇰 |
| `tw` | Taiwan 🇹🇼 |
| `sg` | Singapore 🇸🇬 |
| `in` | India 🇮🇳 |
| `ae` | United Arab Emirates 🇦🇪 |
| `ch` | Switzerland 🇨🇭 |
| `au` | Australia 🇦🇺 |
| `de` | Germany 🇩🇪 |
| `gb` | United Kingdom 🇬🇧 |
| `ca` | Canada 🇨🇦 |
| `other` | Unclassified regions |

### Configuration

```yaml
geoip:
  enabled: true
  database_path: "./GeoLite2-Country.mmdb"
  listen: "0.0.0.0"          # defaults to listener.address if omitted
  port: 1221                  # defaults to listener.port if omitted
  auto_update_enabled: true   # auto-update the GeoIP database
  auto_update_interval: 24h   # check interval
```

The GeoIP router reuses the `listener.username` and `listener.password` for proxy authentication. Region-specific standard proxy URLs select a region by adding the region code to the username, for example `user-us:pass` for US and `user-jp:pass` for Japan.

Key behaviors:
- The GeoIP database (MaxMind GeoLite2-Country) is **auto-downloaded** on first startup
- Auto-update is enabled by default (checks every 24h) with hot-reload -- no restart needed
- Node region classification happens automatically during startup and on every reload
- Nodes whose IP cannot be resolved or looked up are placed in the `other` category

### How to Use

The GeoIP router is an HTTP proxy that listens on its own port. For standard proxy clients such as curl, requests, browsers, and system proxy settings, select a region by adding the region code to the proxy username: `<username>-<region>:<password>`.

#### HTTP Requests

Format: `http://<username>-<region>:<password>@<geoip_host>:<geoip_port>`

```bash
# Route through Japanese nodes
curl -x http://user-jp:pass@localhost:1221 http://example.com

# Route through US nodes
curl -x http://user-us:pass@localhost:1221 http://example.com

# Route through Hong Kong nodes
curl -x http://user-hk:pass@localhost:1221 http://example.com

# Route through Singapore nodes
curl -x http://user-sg:pass@localhost:1221 http://example.com

# No region suffix = use global pool (all nodes)
curl -x http://user:pass@localhost:1221 http://example.com
```

Proxy URL paths such as `http://user:pass@localhost:1221/us/` are not reliable with standard HTTP proxy clients: curl, requests, browsers, and system proxy settings do not forward that proxy URL path to the proxy server.

#### HTTPS Requests (CONNECT Tunnel)

For HTTPS CONNECT requests, use the same username suffix in the proxy URL:

```bash
# Route HTTPS through Japanese nodes
https_proxy=http://user-jp:pass@localhost:1221 curl https://www.google.com

# Route HTTPS through US nodes
https_proxy=http://user-us:pass@localhost:1221 curl https://www.google.com

# No region suffix = use global pool
https_proxy=http://user:pass@localhost:1221 curl https://www.google.com
```

#### Using with Applications

**Environment variables:**

```bash
# Use Japanese nodes for all traffic
export http_proxy=http://user-jp:pass@your-server:1221
export https_proxy=http://user-jp:pass@your-server:1221

# Use global pool (all nodes)
export http_proxy=http://user:pass@your-server:1221
export https_proxy=http://user:pass@your-server:1221
```

**Browser proxy extensions (SwitchyOmega, FoxyProxy, etc.):**

- Protocol: HTTP
- Server: your-server-ip
- Port: 1221
- Username/Password: as configured in `listener`
- For region-specific routing: use a region username suffix, e.g. `user-jp` with the same password

**Python requests:**

```python
import requests

proxies = {
    "http": "http://user-jp:pass@your-server:1221",
    "https": "http://user-jp:pass@your-server:1221",
}
r = requests.get("http://example.com", proxies=proxies)
```

**Go net/http:**

```go
proxyURL, _ := url.Parse("http://user-jp:pass@your-server:1221")
client := &http.Client{
    Transport: &http.Transport{
        Proxy: http.ProxyURL(proxyURL),
    },
}
resp, err := client.Get("http://example.com")
```

### How It Works

1. On startup, each node's server IP is resolved and looked up in the MaxMind GeoLite2-Country database
2. Nodes are grouped into per-region pools (`pool-jp`, `pool-kr`, `pool-us`, etc.) with independent health checking
3. The GeoIP router listens on its own port and selects regions from the proxy-auth username suffix for standard clients
4. Matching requests are routed through the corresponding region pool; unmatched requests use the global pool
5. Each region pool uses the same scheduling algorithm configured in the `pool` section
6. DNS lookup results are cached to avoid repeated resolution on reload

## Supported Protocols

| Protocol | URI Schemes | Transport |
|----------|-------------|-----------|
| VLESS | `vless://` | TCP, WS, HTTP/2, gRPC, HTTPUpgrade; TLS/Reality/uTLS |
| VMess | `vmess://` | WS, HTTP/2, gRPC, HTTPUpgrade; TLS/uTLS |
| Trojan | `trojan://` | WS, HTTP/2, gRPC, HTTPUpgrade; TLS/Reality/uTLS |
| Shadowsocks | `ss://` | Direct; SIP002 format |
| Hysteria2 | `hysteria2://`, `hy2://` | QUIC-based |
| TUIC | `tuic://` | QUIC-based |
| AnyTLS | `anytls://` | TLS |
| SOCKS5 | `socks5://`, `socks://` | Direct |
| HTTP | `http://`, `https://` | Direct |

## Node Sources

### Inline Nodes

```yaml
nodes:
  - uri: "vless://uuid@server:443?security=tls&type=ws&path=/path#Name"
```

### Nodes File

```yaml
nodes_file: nodes.txt
```

One proxy URI per line. Lines starting with `#` are comments.

### Subscriptions

```yaml
subscriptions:
  - "https://provider.example/api?token=xxx"

subscription_refresh:
  enabled: true
  interval: 1h
```

Supports Base64, plain text, and Clash YAML formats. When subscriptions are configured, fetched nodes are written to `nodes_file`. Subscription changes trigger automatic hot-reload without restart.

### Free Proxy Sources

```yaml
free_proxy_max_nodes: 0
free_proxy_filter:
  enabled: true
  min_tier: simple_web
  workers: 200
  timeout: 2s
  max_candidates: 0
  probes:
    http: http://cp.cloudflare.com/generate_204
    https: https://example.com/
free_proxy_sources:
  - name: "local-free-list"
    file: free-proxies.txt
    format: txt
    default_scheme: http
    enabled: true
    # max_nodes: 0 means parse the whole source
    max_nodes: 0
    max_bytes: 2097152
  - name: "remote-json-list"
    url: "https://example.com/free-proxies.json"
    format: json
    timeout: 8s
    enabled: false
    # max_nodes: 0 means parse the whole source
    max_nodes: 0
    max_bytes: 2097152
```

Free proxy sources are candidate feeds loaded after inline/file/subscription nodes. When `free_proxy_filter.enabled=true`, candidates are deduplicated and validated with a bounded Go worker queue before activation; only proxies meeting `min_tier` are appended as runtime `source=free_proxy` nodes and shown in the UI. `http_basic` requires the HTTP 204 probe to pass; `simple_web` also requires the HTTPS probe to return the expected example page. Each source is downloaded and parsed in full by default in the background candidate pipeline. `free_proxy_max_nodes: 0` means all accepted proxies may be activated; set a positive value only when you explicitly want a final runtime cap. Free proxy source nodes are runtime inputs and are **not** written back to `nodes.txt`. Sources and filter settings can be managed from Settings → Free Proxy Sources.

Supported MVP formats:

- `txt`: one proxy per line, accepting either `host:port` (defaults to `http://`, or `default_scheme` when set) or a full `http://`, `https://`, `socks5://`, or `socks://` URI.
- `json`: arrays or wrapped objects (`proxies`, `data`, or `items`) with either `uri` / `url` fields, or `ip` / `host` / `address` + `port` + optional `protocol` / `type`.

Relative `file` paths are resolved relative to `config.yaml`.

## WebUI Dashboard

Access at `http://your-server:9091` (configurable via the `management` section).

Features:

- **Dashboard**: Real-time node status, traffic charts with selectable time windows, region availability, latency monitoring
- **Node Overview**: Full node table with region/status/latency filters, sorting, refresh, and proxy copy actions
- **Node Quality**: Background Cloudflare compatibility and IP reputation jobs for large node lists, cached results, failed-node retry, server-side result pagination, and composite quality ranking
- **Node Config**: Add/edit/delete inline nodes and subscription URLs
- **Diagnostics**: Connectivity testing and node state export
- **Console**: Real-time application logs (last 1000 lines, WebSocket streaming)
- **Settings**: All configuration options editable from the browser, changes persist to `config.yaml`

When `management.password` is empty and no `api_keys` are configured, authentication is bypassed.
For automation, send a configured API key in `X-API-Key` or `Authorization: Bearer <key>`. A WebUI session also works. Use `role: read` for status and masked extraction. When authentication is enabled, `GET /api/extractor?reveal=true` requires an `admin` key or WebUI session. Keep the management API on a private network and use TLS for access from another machine.

## Management API

| Endpoint | Method | Description |
|----------|--------|-------------|
| `/api/auth` | POST | Login with password |
| `/api/settings` | GET, PUT | Read/update settings |
| `/api/nodes` | GET | List all nodes with status |
| `/api/extractor` | GET | Extract proxy endpoints, with credentials masked by default |
| `/api/nodes/{tag}/probe` | POST | Test node connectivity |
| `/api/nodes/{tag}/blacklist` | POST | Manually blacklist a node |
| `/api/nodes/{tag}/release` | POST | Release node from blacklist |
| `/api/nodes/probe-all` | POST | Probe all nodes (SSE stream) |
| `/api/quality/jobs` | POST | Create a background Cloudflare/reputation/combined quality job |
| `/api/quality/jobs/{id}` | GET | Read background quality job progress and summary |
| `/api/quality/jobs/{id}/results` | GET | Page through stable quality job results |
| `/api/quality/jobs/{id}/cancel` | POST | Cancel an active quality job |
| `/api/cloudflare/check` | GET | Run Cloudflare compatibility checks; add `background=true` for async jobs |
| `/api/cloudflare/cache` | GET, POST, DELETE | Read or clear Cloudflare compatibility cache |
| `/api/reputation/check` | GET | Run IP reputation checks for nodes; add `async=true` for async jobs |
| `/api/reputation/cache` | GET, POST, DELETE | Read or clear IP reputation cache |
| `/api/reputation/ip` | GET | Check reputation for a single IP address |
| `/api/export` | GET | Export node configuration |
| `/api/subscription/config` | GET, PUT | Manage subscription URLs |
| `/api/subscription/status` | GET | Check subscription status |
| `/api/subscription/refresh` | POST | Trigger manual refresh |
| `/api/nodes/config` | GET, POST, PUT, DELETE | CRUD for node config |
| `/api/reload` | POST | Reload sing-box instance |

## Docker Deployment

### docker-compose.yml

The default setup uses host networking (recommended for automatic port management). Volumes mount `config.yaml` and `nodes.txt`:

```yaml
services:
  easy_proxies:
    image: ghcr.io/jasonwong1991/easy_proxies:latest
    container_name: easy_proxies
    restart: unless-stopped
    network_mode: host
    volumes:
      - ./config.yaml:/etc/easy_proxies/config.yaml
      - ./nodes.txt:/etc/easy_proxies/nodes.txt
      - ./logs:/app/logs
```

### Important Notes

- **Create config files first**: `config.yaml` and `nodes.txt` must exist as files before running `docker compose up`. Use `./start.sh` which handles this automatically.
- **Permissions**: Files need write permission for WebUI settings to persist (`chmod 666 config.yaml nodes.txt`).
- **Multi-platform**: Supports amd64 and arm64 architectures.
- **Reload**: `/api/reload` and subscription refresh will interrupt active connections.

### Ports

| Port | Usage |
|------|-------|
| 2323 | Pool proxy entry (pool/hybrid mode) |
| 9091 | WebUI and Management API |
| 1221 | GeoIP region router (when enabled, configurable) |
| 24000+ | Multi-port mode (one per node) |

## Documentation

- [README_ZH.md](README_ZH.md) — Simplified Chinese overview
- [LOCAL_USAGE.md](LOCAL_USAGE.md) — long-running local pool usage (incl. Podman quadlet deployment)
- [AI_PROXY_ACCESS.md](AI_PROXY_ACCESS.md) — stable proxy retrieval for AI agents and scripts
- [PROXY_EXTRACTOR.md](PROXY_EXTRACTOR.md) — proxy extractor page and export formats
- [CF_SCORE.md](CF_SCORE.md) — Cloudflare compatibility scoring
- [IP_REPUTATION.md](IP_REPUTATION.md) — IP reputation checks
- SDKs for [TypeScript](sdk/typescript/README.md) and [Python](sdk/python/README.md)
- [docs/README.md](docs/README.md) — documentation index

## Changelog

See [CHANGELOG.md](CHANGELOG.md) for version history.

## Development

```bash
go test ./...
```

### React WebUI

The Vite, React, and TypeScript frontend lives in `web/`. `./epctl.sh web:dev` starts without an API proxy. To work with an isolated backend listening on port 19093, use `EP_DEV_API_URL=http://127.0.0.1:19093 ./epctl.sh web:dev`. The proxy accepts only explicit IPv4 loopback ports other than 9091. See [delivery and recovery](docs/delivery.md).

```bash
pnpm --dir web install --frozen-lockfile
./epctl.sh web:typecheck
./epctl.sh web:build
./epctl.sh service:build
```

Build the frontend before building the Go binary so it embeds `internal/monitor/assets/dist/`. A binary built without those assets serves the legacy page in `internal/monitor/assets/index.html`. After rebuilding, restart the local service when ready to load the new binary. Keep proxy credentials, subscription URLs, and API keys out of frontend logs and examples.

## Star History

[![Star History Chart](https://api.star-history.com/svg?repos=jasonwong1991/easy_proxies&type=Date)](https://star-history.com/#jasonwong1991/easy_proxies&Date)

## License

MIT License
