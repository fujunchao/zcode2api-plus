# ZCode 4.2.1 默认版本适配实施记录

- 日期：2026-12-16（Asia/Shanghai）
- 工作分支：`codex/zcode-4.2.1-adaptation`（从 `b140985` 分出）
- 客户端样本：本机 `D:\Programs\ZCode`，4.2.1.11467 / build `87f28184`（基线 4.2.0.11320 / `f472766a`）
- 产品版本：`2.15.5-go`
- 生产部署：2026-12-16 已上线 154（容器 `688a744e74ff`），健康检查通过，档案与单次 4.2.1 真机探针 HTTP 200；详见 §5。
- 范围：仅把默认客户端声明与产品版本升级到 4.2.1；未改 HTTP 接口、模型白名单、请求/响应整形、账号池或数据层，未放行 `x-zcode-anomaly-guard`。

## 1. 依据

完整静态逆向见 [ZCode 4.2.1 影响分析](analysis-zcode-v4.2.1-project-impact-20261216.md)，证据在 `.local/zcode-v421-audit-20261216/`。关键结论：

- 默认三块 system（35 / 1,233 / 4,564 B）、Desktop Context（1,100 B）、可选 total-tokens 版（4,615 B）与中文回复提醒（484 B）与 4.2.0 逐字节相同，匹配 3191 档案。
- 端点、API 路径、请求头构造、Anthropic 请求体转换、SDK 版本字面量、模型集合与内置供应商目录未变。
- 4.2.1 客户端本地行为（重复输出中止、Memory 动态 system 段、工作流自动继续等）不改变本项目线协议；启用 `memoryRoot` 的动态段由调用者自带，本项目只检查前两块官方文案后保留整份调用者 system。
- 未对 4.2.1 版本号做真实 Z.AI 端点探针；本版依据是版本头/文案与 4.2.0 的静态一致性。

## 2. 改动

| 范围 | 文件 | 内容 |
| --- | --- | --- |
| 档案精确映射 | `internal/config/zcode_system_profile.go` | `4.2.1 → 3.19.1`；保留 4.2.0/4.1.2；未知 4.2.x 继续回落 legacy |
| 默认与产品版本 | `internal/config/config.go`、`internal/config/profile.go` | 默认 `ZCODE_CLIENT_VERSION=4.2.1`；`AppVersion=2.15.5-go`；回退说明 |
| Compose | `docker-compose.yml` | 默认 `${ZCODE_CLIENT_VERSION:-4.2.1}` |
| 配置/档案回归 | `internal/config/*_test.go`、`internal/upstream/system_profile*_test.go` | 4.2.1 默认/显式映射、头体配对、UA、未知版本负例；保留 4.2.0/4.1.2 |
| 四入口与非模型回归 | `internal/openai/protocol_attribution_http_test.go`、`internal/{claim,oauth,quota}/nonmodel_contract_test.go` | 新增 4.2.1 显式四入口；当前夹具切到 4.2.1，4.2.0 回退用例保留 |
| 启动摘要与探针 | `cmd/zcode2api/client_config_summary_test.go` 等 | 默认/显式摘要与 UA 切到 4.2.1；保留注入脱敏断言 |
| CI | `.github/workflows/ci.yml` | Compose 默认=4.2.1、显式 4.2.1、回退 4.2.0/4.1.2 断言 |
| 文档 | `README.md`、`.env.example`、本记录、发布说明、影响分析、方案 | 4.2.1 默认、回退到 4.2.0、证据与发布门禁 |

## 3. 发布与回退

- 版本标签：`v2.15.5-go`；按原有发布流程由 tag 触发 `release.yml`，同一提交先过完整 CI 后构建 5 个平台二进制与 GHCR 镜像。
- 运行中回退：设置 `ZCODE_CLIENT_VERSION=4.2.0`（必要时同时设 `UPSTREAM_USER_AGENT=ZCode/4.2.0`）并重建容器；或回退镜像到 `v2.15.4-go`。
- 无数据库/数据卷迁移；回退不触碰账号数据。

## 4. 验证记录

- 本地只做静态检查、`gofmt` 与差异检查；按 AGENTS.md 未在开发机运行 Go/前端自动化测试。
- 分支 `codex/zcode-4.2.1-adaptation` 提交 `34660aa14b9d23a917219728f0988b1aa5dcfb1c`（两个提交：`9dba1ef` 适配、`34660aa` 默认切换）：完整 CI [run 49708383970](https://github.com/fujunchao/zcode2api-plus/actions/runs/49708383970) **success**；`test`、`test-race`、`test-repeat`、`frontend`、`docker`、`sdk-compat`、`newapi-compat`、`windows-proxy-journal`、`workflows` 与 5 平台 `cross-build` 全部成功。
- 标签 `v2.15.5-go`（annotated tag 对象 `e2c8f1e939f7ae6e46aa6ff367d078b974ba87f6`，peeled commit 同上）触发 [release run 49709060794](https://github.com/fujunchao/zcode2api-plus/actions/runs/49709060794)：**success**；validate 全套在 tag 指向提交重新通过，5 个平台 build 与 image job 成功。
- [Release v2.15.5-go](https://github.com/fujunchao/zcode2api-plus/releases/tag/v2.15.5-go) 已发布（非 draft / 非 prerelease），5 个附件状态均为 uploaded：`zcode2api-linux-amd64`（19,415,224 B）、`zcode2api-linux-arm64`（18,743,480 B）、`zcode2api-darwin-amd64`（19,915,392 B）、`zcode2api-darwin-arm64`（19,343,810 B）、`zcode2api-windows-amd64.exe`（18,622,976 B）。
- GHCR：`ghcr.io/fujunchao/zcode2api-plus:2.15.5-go` 与 `latest` 经 registry manifest 查询均返回 200 且 digest 相同：`sha256:686f30045ec247c3ae5c5fb71186bb8cc1571167db5b78b06b2c5f6662f6a38f`（OCI image index，含 `linux/amd64` 与 `linux/arm64`）。
- 记录文件：`.local/zcode-v421-audit-20261216/release-run-49709060794.json`、`release-v2.15.5-go.json`、`release-watch-49709060794.log`、`check-ghcr.cjs`。
- 生产部署与部署后探针见 §5。

## 5. 生产部署与验证（2026-12-16，154）

### 5.1 变更前状态

- 生产目录 `/opt/1panel/apps/local/zcode2api`；容器 `zcode2api`（`d5b333022f94`）运行 `ghcr.io/fujunchao/zcode2api-plus:2.15.4-go`（镜像 ID `sha256:56d739f29981d17d3c4ef4e09aee92dafb4aea16e82ae78069db2aeba04de6fc`），`running/healthy`，`/meta` 为 `{"version":"2.15.4-go"}`。
- 容器环境没有 `ZCODE_CLIENT_VERSION` 或 `UPSTREAM_USER_AGENT` 覆盖，数据卷 `/opt/1panel/apps/local/zcode2api/data -> /data (rw)` 正常。
- Compose 备份：`/opt/1panel/apps/local/zcode2api/docker-compose.yml.backup-v2.15.5-20261216T033128Z`（0600，SHA-256 `1c377f88ab5421c0d7f7493b11d3bc88e502294ee324b14c0567369bf985f08e`），与变更前 Compose 逐字节相同。

### 5.2 部署步骤与核验

1. 先 `docker pull ghcr.io/fujunchao/zcode2api-plus:2.15.5-go`，镜像 ID / RepoDigest 均为 `sha256:686f30045ec247c3ae5c5fb71186bb8cc1571167db5b78b06b2c5f6662f6a38f`（linux/amd64）。
2. 仅将部署 Compose 第 5 行镜像标签由 `2.15.4-go` 改为 `2.15.5-go`（diff 仅此一行，新 SHA-256 `653dc09e3e5a43189c2070a3ef9e41931840c4b719994ca8a9625a6fd3e4e24c`）；`docker compose config` 确认镜像为 `2.15.5-go`，未设置 `ZCODE_CLIENT_VERSION` / `UPSTREAM_USER_AGENT`。
3. 执行 `docker compose up -d --no-build --pull never --force-recreate zcode2api`，容器 `688a744e74ff` 于 `2026-12-16T03:32:10.759Z` 启动；数据卷原样挂载，未清空或覆盖 `/data`。
4. 容器终态：`running/healthy`，`RestartCount=0`；`/meta` 返回 HTTP 200 `{"version":"2.15.5-go"}`；版本环境变量仍只有 `ZCODE_DATA_DIR=/data`，没有 `ZCODE_CLIENT_VERSION` / `UPSTREAM_USER_AGENT` 覆盖。
5. 启动摘要：`version=4.2.1 version_status=valid system_profile=3.19.1 system_profile_exact=true upstream_user_agent_override=false`。

### 5.3 4.2.1 生产验证

- **不发送请求的干跑**：`docker exec zcode2api zcode2api probe --dry-run` 显示 `client_version=4.2.1`、`system_profile=3.19.1`、3 块，指纹 `7779642ea44a4696` / `aac4ba4cc7b555b3` / `929856d5f112c283`，模型 `glm-5.3-flash`。
- **单次真机探针**：`docker exec zcode2api zcode2api probe -max-tokens 64 -effort low -timeout 90s`，使用默认 4.2.1 身份与 3191 文案，返回 `ok=true`、`system_source=builtin`、`system_blocks=3`、`http_status=200`、`elapsed_ms=1342`、`model=glm-5.3-flash`、`upstream=zcode_configured_upstream`、`egress=account_proxy`。
- 说明：这是一条受控短请求，会消耗少量账号额度；未做官方客户端端到端、并发/24 小时灰度或回滚演练。生产回滚方式：恢复 Compose 备份（或把镜像标签改回 `2.15.4-go`）后重建服务；或在 Compose 显式设 `ZCODE_CLIENT_VERSION=4.2.0`（如覆盖 UA 同时设 `UPSTREAM_USER_AGENT=ZCode/4.2.0`）并重建。无数据结构迁移，回滚不触碰 `/data`。
- 取证：本机 `.local/zcode-v421-audit-20261216/production-deploy-20261216.json`。
