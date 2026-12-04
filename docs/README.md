# 文档索引

## 根目录（按主题）

| 文档 | 说明 |
| --- | --- |
| [README.md](../README.md) / [README_ZH.md](../README_ZH.md) | 项目总览（EN / 中文） |
| [CHANGELOG.md](../CHANGELOG.md) | 版本变更日志 |
| [LOCAL_USAGE.md](../LOCAL_USAGE.md) | 本地长期代理池使用说明 |
| [AI_PROXY_ACCESS.md](../AI_PROXY_ACCESS.md) | AI 代理获取说明 |
| [PROXY_EXTRACTOR.md](../PROXY_EXTRACTOR.md) | Proxy Extractor 使用说明 |
| [CF_SCORE.md](../CF_SCORE.md) | Cloudflare 评分机制 |
| [IP_REPUTATION.md](../IP_REPUTATION.md) | IP 信誉检查 |
| [TypeScript SDK](../sdk/typescript/README.md) / [Python SDK](../sdk/python/README.md) | 安装、鉴权和 API 示例 |
| [WebUI 开发](../README_ZH.md#开发验证) | 前端开发代理、构建与嵌入 |
| [交付与故障恢复](delivery.md) | PR 验证、正式发布、部署、回滚与资源回收 |

## 设计与验证

| 文档 | 说明 |
| --- | --- |
| [命名本地节点源](specs/local-node-sources.md) | 本地源导入、草稿与应用、跨来源去重的设计 |
| [命名本地节点源验证](testing/local-node-sources.tdd.md) | 回归、覆盖率与隔离运行记录 |
| [启动与重载时序验证](testing/startup-reload-order.tdd.md) | 启动、重载及端口搬移的回归证据 |
| [订阅归属验证](testing/subscription-names.tdd.md) | 订阅名称识别、缓存回退与节点搜索的验证记录 |

> 业务设计文档（free-proxy 源方案、分级规则、订阅刷新等）与运维看板存放在**私有仓库**（`easy-proxies-ops`），不随本仓库分发。