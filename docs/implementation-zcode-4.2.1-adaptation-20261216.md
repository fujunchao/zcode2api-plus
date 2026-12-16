# ZCode 4.2.1 默认版本适配实施记录

- 日期：2026-12-16（Asia/Shanghai）
- 工作分支：`codex/zcode-4.2.1-adaptation`（从 `b140985` 分出）
- 客户端样本：本机 `D:\Programs\ZCode`，4.2.1.11467 / build `87f28184`（基线 4.2.0.11320 / `f472766a`）
- 产品版本：`2.15.5-go`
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
- 分支提交的完整 CI、tag 对应提交的 release 验证、附件与镜像核对结果在发布后回写于此；对应 tag 与提交以 GitHub Actions 实际记录为准。
