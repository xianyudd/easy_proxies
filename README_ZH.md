# Easy Proxies

[English](README.md) | 简体中文

Easy Proxies 是一个基于 sing-box 的代理池管理工具。

目标是把大量上游节点统一成稳定的本地 HTTP/SOCKS5 代理入口，同时支持按节点独立端口访问。

## 当前能力

- 运行模式：`pool`、`multi-port`、`hybrid`。
- 实际构建的上游协议：`vmess`、`vless`、`trojan`、`ss/shadowsocks`、`hysteria2/hy2`、`socks5/socks`、`http/https`、`anytls`、`tuic`。
- 节点来源：
  - `config.yaml` 的 `nodes`
  - `nodes_file`（每行一个 URI）
  - `subscriptions`（支持 Base64/纯文本/Clash YAML 解析）
- 自动健康检查、失败熔断和黑名单恢复。
- Web 管理面板 + API：
  - 节点状态/探测/导出
  - **手动拉黑/解封节点**
  - 动态设置（`external_ip`、`probe_target`、`skip_cert_verify`、`geoip`）
  - 节点配置增删改查 + 重载
  - 订阅状态查询 + 手动刷新 + **保存即时生效**
  - **实时日志控制台**（最近 1000 行，WebSocket 流式传输）
- 新增可配置 DNS 解析器（对 VMess 域名节点非常关键）。
- 可选 GeoIP 标记（支持 JP/KR/US/HK/TW/SG 地域分区，可在 WebUI 中开关，支持自动更新和热重载）。
- **可配置日志轮转**，支持大小限制、备份数量和压缩。

## 快速开始

### 1）准备配置

```bash
cp config.example.yaml config.yaml
cp nodes.example nodes.txt
```

编辑 `config.yaml`，并配置节点来源（`nodes.txt` / `subscriptions` / `nodes`）。

### 2）启动

推荐使用本地控制脚本：

```bash
./epctl.sh service:start
./epctl.sh service:status
```

Docker：

```bash
./start.sh
# 或
docker compose up -d
```

本地运行：

```bash
go run ./cmd/easy_proxies -config config.yaml
```

前端开发：

```bash
./epctl.sh web:dev
```

## 最小配置示例（Pool）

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

## DNS 配置说明

`dns` 会同时影响 sing-box DNS 客户端和 VMess 域名拨号解析：

```yaml
dns:
  server: 223.5.5.5
  fallback_servers:    # 备用 DNS 服务器（主 DNS 解析失败时使用）
    - 8.8.8.8
    - 1.1.1.1
  port: 53
  strategy: prefer_ipv4
```

`strategy` 可选值：

- `as_is`
- `prefer_ipv4`
- `prefer_ipv6`
- `ipv4_only`
- `ipv6_only`

如果日志中出现 `lookup <domain>: empty result`，请优先检查该 DNS 配置是否可达且策略合理。

## 运行模式

- `pool`：所有节点共享一个本地 HTTP/SOCKS5 入口。
- `multi-port`：每个节点一个独立本地 HTTP/SOCKS5 端口。
- `hybrid`：同时启用 pool + multi-port。

## GeoIP 地区入口用法

GeoIP 地区入口复用 `listener.username/password` 做认证。标准代理客户端（curl、requests、浏览器扩展、系统代理）不会把代理 URL 里的 `/us/`、`/jp/` path 传给代理服务端，因此地区选择使用“用户名后缀”：

```bash
# 全局池
curl -x http://user:pass@127.0.0.1:1221 http://example.com

# 美国地区池
curl -x http://user-us:pass@127.0.0.1:1221 http://example.com

# 日本地区池
curl -x http://user-jp:pass@127.0.0.1:1221 http://example.com
```

不要把 `http://user:pass@127.0.0.1:1221/us/` 当成标准可复制代理；多数客户端会忽略这个 path，实际仍走全局池。

## 节点来源行为

- 配置了 `subscriptions` 时：
  - 会抓取订阅节点并追加到运行节点列表
  - `nodes_file` 作为订阅节点写入路径
  - 启动阶段不再从 `nodes_file` 读取节点
- `free_proxy_sources` 是免费代理候选源，会在订阅源 / 节点文件 / 内联节点之后处理；开启 `free_proxy_filter.enabled=true` 后，系统会先抓取、去重并用有界 worker 自动预筛，只有达到 `min_tier` 的代理才会作为 `source=free_proxy` 运行节点展示。`http_basic` 要求 HTTP 204 探针通过；`simple_web` 还要求 HTTPS example 探针通过。默认每个源会全量下载/解析并进入后台候选处理；`free_proxy_max_nodes: 0` 表示最终运行入池也不额外截断；只有填写正数时才限制最终入池数量；单源 `max_nodes: 0` 表示该源全量解析，可用正数 `max_nodes`/`max_bytes` 做显式保护；也可以在设置页“免费代理源”中添加/启用/删除源。
- `nodes`（内联节点）只要存在就会参与运行。

## 协议支持注意事项

运行时真正支持的协议：

- `vmess`
- `vless`
- `trojan`
- `ss` / `shadowsocks`
- `hysteria2` / `hy2`
- `socks5` / `socks`
- `http` / `https`
- `anytls`
- `tuic`

订阅解析阶段可能识别到更多 URI 前缀（兼容输入），但不在上述列表中的协议会在构建阶段被跳过。

## 管理 API（核心）

- `POST /api/auth`
- `GET|PUT /api/settings`
- `GET /api/nodes`
- `GET /api/extractor`（提取代理入口，默认脱敏）
- `POST /api/nodes/{tag}/probe`
- `POST /api/nodes/{tag}/release`
- `POST /api/nodes/{tag}/blacklist`
- `POST /api/nodes/probe-all`（SSE）
- `POST /api/quality/jobs`（创建后台 CF / IP 信誉 / 组合质量检测任务）
- `GET /api/quality/jobs/{id}`（查询后台任务进度和汇总）
- `GET /api/quality/jobs/{id}/results`（分页读取后台任务结果）
- `POST /api/quality/jobs/{id}/cancel`（取消后台任务）
- `GET /api/cloudflare/check`（CF 兼容性检测；大规模扫描可加 `background=true`）
- `GET|POST|DELETE /api/cloudflare/cache`
- `GET /api/reputation/check`（IP 信誉检测；大规模扫描可加 `async=true`）
- `GET|POST|DELETE /api/reputation/cache`
- `GET /api/reputation/ip`
- `GET /api/export`
- `GET|PUT /api/subscription/config`
- `GET|POST /api/subscription/status|refresh`
- `GET|POST|PUT|DELETE /api/nodes/config[...]`
- `POST /api/reload`

`management.password` 为空且未配置 `api_keys` 时，Web/API 不要求登录。
自动化程序可通过 `X-API-Key` 或 `Authorization: Bearer <key>` 发送已配置的 API Key，也可使用 WebUI 会话。查状态和脱敏提取用 `role: read`；启用鉴权后，`GET /api/extractor?reveal=true` 需要 `admin` Key 或 WebUI 会话。管理端宜留在私有网络，跨机器访问时使用 TLS。

## 重要运行说明

- 重载（`/api/reload` 或订阅刷新）会中断现有连接。
- Settings API 会把配置写回 `config.yaml`；部分设置需要重载后才能完全生效。
- 省略项默认值可在 `internal/config/config.go` 中查看。
- 日志轮转通过 `log` 配置段设置；当 `output: file` 时，日志同时写入控制台和文件，并自动轮转。

## WebUI 页面

访问地址默认是 `http://127.0.0.1:9091`。

主要页面：

- `代理提取`：按地区、协议格式和数量提取代理，并支持复制。
- `节点总览`：展示全部节点，支持地区、可用性、延迟筛选和排序。
- `待确认节点`：确认地区归属，减少错误路由与池污染。
- `节点配置`：维护节点配置条目与重载相关操作。
- `节点质量`：进入页面自动加载缓存；全量扫描和失败重试通过后台任务执行，结果服务端分页返回，避免 6000+ 节点时阻塞页面；展示 CF 评分、IP 风险和综合质量排名。后端也支持通过 `quality_check` 配置定时刷新质量缓存。
- `运行状态`：展示节点状态、实时流量和可切换时间尺度的带宽图。
- `日志诊断`：查看实时日志和运行摘要。
- `API Key`：签发、启停和轮换访问凭证。
- `系统设置`：维护配置并写回 `config.yaml`。

## 相关文档

- [README.md](README.md) — 英文总览
- [LOCAL_USAGE.md](LOCAL_USAGE.md) — 本地长期代理池使用说明（含本机 Podman quadlet 部署）
- [AI_PROXY_ACCESS.md](AI_PROXY_ACCESS.md) — AI Agent / 自动化脚本获取代理
- [PROXY_EXTRACTOR.md](PROXY_EXTRACTOR.md) — 代理提取页与导出格式
- [CF_SCORE.md](CF_SCORE.md) — Cloudflare 兼容性评分
- [IP_REPUTATION.md](IP_REPUTATION.md) — IP 信誉检查
- SDK 接入：[TypeScript](sdk/typescript/README.md) / [Python](sdk/python/README.md)
- [docs/README.md](docs/README.md) — 文档索引

## 更新日志

详见 [CHANGELOG.md](CHANGELOG.md)。

## 开发验证

```bash
go test ./...
```

React WebUI 位于 `web/`，使用 Vite、React 和 TypeScript。`./epctl.sh web:dev` 默认不转发 API。确需联调时，先启动使用独立端口和合成数据的后端，例如 `EP_DEV_API_URL=http://127.0.0.1:19093 ./epctl.sh web:dev` 显式连接已启动的隔离实例。代理只接受明确指定的 IPv4 回环地址和端口，拒绝 `9091`。发布及回滚见[交付与恢复说明](docs/delivery.md)。

```bash
pnpm --dir web install --frozen-lockfile
./epctl.sh web:typecheck
./epctl.sh web:build
./epctl.sh service:build
```

先构建前端再构建 Go 二进制，才能嵌入 `internal/monitor/assets/dist/`。未嵌入该目录的二进制会回退到 `internal/monitor/assets/index.html`。构建完成后，重启本地服务才会加载新二进制。前端日志和文档示例不要输出真实代理凭据、订阅 URL 或 API Key。

## Star History

[![Star History Chart](https://api.star-history.com/svg?repos=jasonwong1991/easy_proxies&type=Date)](https://star-history.com/#jasonwong1991/easy_proxies&Date)

## 许可证

MIT License
