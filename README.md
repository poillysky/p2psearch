# P2P Search

自托管 eD2K / KAD 搜索容器（MVP）。基于 [goed2k/core](https://github.com/goed2k/core)。

## 一键启动

```bash
mkdir -p config
cp config.example.yaml config/config.yaml
docker compose up -d --build
```

打开 http://localhost:8080

Docker Hub 镜像：`poillysky/p2psearch:1.0.3`（linux/amd64）。

## API

| 接口 | 说明 |
|------|------|
| `GET /health` | 存活检查 |
| `GET /api/status` | 引擎 / KAD / High-Low ID 状态 |
| `GET /api/diagnostics` | 网络端口、服务器明细、最近一次搜索诊断（含各服务器原始返回条数） |
| `GET /api/search?q=关键词&limit=50&wait=15` | 阻塞搜索 |
| `GET /api/search/stream?...` | SSE 流式搜索（实时追加结果） |
| `POST /api/search/jobs` | 创建异步搜索任务（网页端使用，新任务会取消旧网页任务） |
| `GET /api/search/jobs/{id}` | 查询任务状态 |
| `GET /api/search/jobs/{id}/results` | 获取任务结果 |
| `GET /api/search/jobs/{id}/stream` | 订阅任务 SSE（支持断线回放） |
| `POST /api/search/jobs/{id}/cancel` | 取消任务并保留部分结果 |
| `POST /api/v1/search/jobs` | 创建外部异步任务（需 API Key） |
| `GET /api/v1/search/jobs` | 任务列表（支持 status / query 过滤，需 API Key） |
| `GET /api/v1/search/jobs/{id}` | 查询外部任务状态（需 API Key） |
| `GET /api/v1/search/jobs/{id}/results` | 获取外部任务结果（需 API Key） |
| `GET /api/v1/search/jobs/{id}/stream` | 订阅外部任务 SSE（需 API Key） |
| `POST /api/v1/search/jobs/{id}/cancel` | 取消外部任务（需 API Key） |
| `GET /search?q=...` | 同阻塞搜索 |
| `GET /api/watch` | 关注词列表 |
| `POST /api/watch` | 添加关注词（后台定时补搜、去重累计） |
| `GET /api/watch/results?id=` | 关注词累计结果 |
| `POST /api/watch/run` | 立即补搜某个关注词 |
| `POST /api/watch/toggle` | 暂停 / 启用关注词 |
| `DELETE /api/watch/{id}` | 删除关注词及累计结果 |
| `POST /api/apikey` | 生成 / 清除 RexHub 接入用 API Key |
| `GET /api/rexhub/search` | RexHub 范围搜索格式（需 API Key） |
| `GET /search/scope` | 同上，兼容 RexHub 路径别名 |
| `GET /api/rexhub/ping` | RexHub 连通性测试（需 API Key） |

搜索参数（阻塞与流式接口通用）：

- `mode`：`smart`（默认，本地 + 全局 + KAD + 多轮补搜）、`local`（仅已连 TCP 服务器）、`global`（仅 UDP GlobSearch）、`kad`（仅 KAD）
- `min_size` / `max_size`：文件大小字节范围
- `min_sources` / `min_complete_sources`：最小源数 / 完整源数
- `extension`：扩展名（如 `mkv`）
- `strict`：`1` 时只保留文件名包含全部查询词的条目（无命中时自动回退）
- `wait`：等待秒数；`limit`：条数上限（0 表示按配置）

```bash
curl -s "http://localhost:8080/api/search?q=ubuntu&limit=50&wait=15&mode=smart"
```

返回字段：`filename`、`size`、`ed2k`、`sources`、`complete_sources`、`hash`、`source`，以及 `mode`、`diagnostics`（搜索诊断）。

## RexHub 接入

在设置页「API 接入（RexHub）」生成 API Key 后，RexHub 后端可通过 API 聚合本服务结果：

```bash
curl -s "http://localhost:8080/api/rexhub/search?keyword=ubuntu&page=1&page_size=20&mode=smart&wait=10" \
  -H "X-API-Key: p2p_..."
```

- 返回结构与 RexHub `/search/scope` 一致：`scope`、`keyword`、`page`、`sourceErrors`、`items`、`hasMore`
- `items` 字段对齐 RexHub `ScopeSearchItem`：`id`、`hash`、`source`、`sourceLabel`、`category`、`title`、`sizeBytes`、`sizeLabel`、`publishedAt`、`magnet`、`ed2k`、`links`、`thumbUrl`、`detailKind`、`detailId`、`boardFid`
- 额外字段：`ed2kHash`、`sources`、`completeSources`、`extension`、`fileType`、`network`
- `hash` 默认返回 `null`，避免 RexHub 误按本地详情页跳转；需要时可传 `hash_mode=ed2k`
- 支持 `scope`、`page`、`page_size`、`sort_type`（`relevance`/`size`，`date` 因无发布时间按默认顺序）、`filter_size`、`source`、`mode`、`wait`、`min_sources`、`extension`、`strict` 等参数
- p2psearch 无发布时间，`filter_time` 会被忽略并在 `warnings` 中提示
- 分页结果有 90 秒内存缓存：第 1 页保持快速返回，后续翻页复用缓存并保持已返回前缀稳定
- 鉴权：`X-API-Key: <key>` 或 `Authorization: Bearer <key>`

## 前端功能

- 搜索历史与多标签页（结果与标签保存在浏览器本地）；切换标签不中断后台任务，开始新搜索会立即取消前一个网页搜索并保留其部分结果
- 结果排序（源数 / 完整源 / 大小 / 文件名）、类型 / 大小 / 扩展名 / 排除词过滤、近似文件名合并折叠
- 搜索模式切换与诊断弹窗（High / Low ID、端口、服务器明细、各服务器原始返回）
- 关注词页（`/watch`）：后台按间隔补搜并累计去重结果，数据保存在 `config.yaml` 同目录的 `watches.json`

## 配置

复制 `config.example.yaml` 为 `config.yaml` 后按需修改：

- 优先服务器列表（默认 2026-09 高活跃节点）
- `server.met` 自动地址：`http://upd.emule-security.org/server.met`
- 每 `refresh_hours`（默认 8）小时刷新列表并重连
- KAD / UPnP / 搜索超时与 limit
- 115 离线：在本地 `config.yaml` 填写 cookie（勿提交仓库）

环境变量可覆盖（`GOED2K_SERVERS`、`GOED2K_KAD`、`HTTP_ADDR` 等）。

## 本地运行（Go 1.26+）

```bash
go mod tidy
go run ./cmd/p2psearch
```

## 代理

在 `config.yaml`：

```yaml
proxy:
  url: "http://127.0.0.1:7890"   # 或 socks5://127.0.0.1:7890
```

也可设环境变量：`P2PSEARCH_PROXY` / `PROXY_URL` / `HTTP_PROXY`。

**能搜更多吗？**

| 代理类型 | 作用 |
|----------|------|
| HTTP/HTTPS | 拉取 `server.met` / `nodes.dat`（被墙时更稳）→ 引导更好，间接可能多一点 |
| SOCKS5 / TUN / VPN | 才能代理 **eD2K TCP（搜服务器）**；KAD 还依赖 UDP，系统 TUN 最完整 |

纯 HTTP 代理**不会**把搜索请求本身送进代理。运营商若屏蔽 eD2K 端口，建议 Clash 等开 **TUN 模式**，比只填 HTTP 代理有效得多。

## MVP 范围

已完成：自动连服务器 + KAD、搜索 API、结果含 ed2k、Web 一键复制、Docker、server.met 定时刷新、出站代理配置、115 离线推送、结果过滤/排序/聚类、搜索历史与多标签、搜索模式与诊断、后台关注词补搜。

第二阶段预留：更细的端口可达性探测与元数据校验。
