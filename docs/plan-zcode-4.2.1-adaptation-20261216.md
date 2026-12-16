# ZCode 4.2.1 默认版本升级与 v2.15.5-go 发布方案

- 方案日期：2026-12-16（Asia/Shanghai）
- 基线：分支 `codex/zcode-4.2.0-adaptation`，HEAD `b140985`（`v2.15.4-go` 之后的文档提交）
- 当前默认：`ZCODE_CLIENT_VERSION=4.2.0` → 3191 档案；当前产品版本：`2.15.4-go`
- 状态：**已实施、发布并部署生产验证**（2026-12-16；`v2.15.5-go`，分支 CI 与 release 均成功；生产 154 已更新，单次 4.2.1 真机探针 HTTP 200，实际记录见 [实施记录](implementation-zcode-4.2.1-adaptation-20261216.md)）。

## 1. 目标与边界

把未设置环境变量时的默认客户端声明从 `4.2.0` 升到 `4.2.1`，仍精确复用已核验的 3191 文案档案；完成回归、推送并发布小版本。

**不改的东西：** 不处理 `x-zcode-anomaly-guard`（继续过滤，另立受控验证）；不改 Responses、模型白名单、路由、鉴权、请求上限、反代或数据层；不改变 `ZCODE_CLIENT_VERSION` 的显式回退机制；不新增迁移。

依据：`.local/zcode-v421-audit-20261216/` 完整逆向（最终报告 [analysis-zcode-v4.2.1-project-impact-20261216.md](analysis-zcode-v4.2.1-project-impact-20261216.md)）：

- 默认 system 三块（35 / 1,233 / 4,564 B）、Desktop Context（1,100 B）、可选 total-tokens 版与中文提醒均与 4.2.0 逐字节相同，匹配项目 3191 档案；协议端点、请求头、请求体、模型集合与 SDK 常量均未变。
- 其余变化是客户端本地行为与工具/记忆提示词；启用 `memoryRoot` 的动态 Memory 段仍属调用者 system，前两块不变，项目 JWT/API Key 路径均保留该调用者内容。

## 2. 建议版本与分支

- **建议发布版本：`v2.15.5-go`（patch）**。本次是默认档案切换、测试与文档更新，无 API/数据/部署结构变化；`v2.15.4-go` 本身就是同类默认切换的先例。若要把“小版本”定义为 minor，则改用 `v2.16.0-go`，变更内容不变。
- 从当前 HEAD 新建工作分支 **`codex/zcode-4.2.1-adaptation`**（保留旧分支与 `v2.15.4-go` 不动），只推 `origin`；`upstream` 只读。
- 不创建 PR/不合并 `go-rewrite`，除非另行要求；发布 tag 指向本次分支提交，沿用上一版流程。

## 3. 代码与文档改动清单

### 3.1 核心切换

1. `internal/config/zcode_system_profile.go`
   - 在 `ZcodeSystemProfileForExact` 精确枚举中加入 `"4.2.1"`，与 `"4.2.0"`、`"4.1.2"` 一样返回 3191。
   - 更新注释：记录 2026-12-16 样本（4.2.1.11467 / `87f28184`）三块 system、Desktop Context、可选变体逐字节核验结果与证据目录。
   - 保持精确枚举，不做区间/前缀匹配；`4.2`、`4.2.0.1`、`4.2.1.1`、`4.2.2` 仍为未知并回落 legacy。
2. `internal/config/config.go`
   - `ZcodeClientVersion = env("ZCODE_CLIENT_VERSION", "4.2.1")`，补 4.2.1 核验注释，保留回退说明（`ZCODE_CLIENT_VERSION=4.2.0` / `4.1.2`）。
   - `AppVersion = "2.15.5-go"`（若确认改为其它版本号，同步此处）。
3. `internal/config/profile.go`
   - 只更新注释中的默认版本示例（4.2.0→4.2.1）；不改任何派生逻辑。
4. `docker-compose.yml`
   - 默认值改为 `${ZCODE_CLIENT_VERSION:-4.2.1}`；保留环境变量覆盖。

### 3.2 测试与 CI

5. `internal/config/zcode_system_profile_test.go`
   - 增加 `4.2.1`（含首尾空白）→ 3191 的映射用例；保留 4.2.0/4.1.2；把未知版本样例改为 `4.2.2` / `4.2.0.1` 等，确保 **4.2.1 本身不再作为未知负例**。
6. `internal/config/version_env_test.go`
   - `defaults` 与 `explicit_current` 期望改为 4.2.1 / `ZCode/4.2.1`；回退用例同时覆盖 `4.2.0` 与 `4.1.2`（档案仍 3191、exact=true）。
7. `internal/config/version_test.go`
   - 默认版本断言改 4.2.1，并更新“已登记且通过验证”的注释。
8. `internal/upstream/system_profile_3191_test.go` 与 `system_profile_test.go`
   - 增加 4.2.1 的档案别名与默认/显式头体配对断言（三块文案、缓存布局、Desktop Context、`X-ZCode-App-Version`、模型 UA、`anthropic-version`/beta、入口与非模型请求）。保留 4.2.0 用例和回退覆盖。
9. `cmd/zcode2api/client_config_summary_test.go`、`cmd/zcode2api/probe_test.go`
   - 默认/显式摘要期望与 UA 切到 4.2.1；继续验证非法版本、换行注入脱敏、`--client-version` 覆盖。
10. `internal/openai/protocol_attribution_http_test.go`、`internal/claim/nonmodel_contract_test.go`、`internal/oauth/nonmodel_contract_test.go`、`internal/quota/nonmodel_contract_test.go`
    - 当前版本夹具从 4.2.0 改为 4.2.1（头、UA、`app_version` 参数与版本来源的贯穿断言），并保留旧版本回退用例；不要只改预期字符串而丢断言。
11. `.github/workflows/ci.yml`
    - Compose 断言：未设置默认 = 4.2.1；显式 `ZCODE_CLIENT_VERSION=4.2.1` = 4.2.1；回退 `4.2.0` 与 `4.1.2` 各自生效。
    - 任何其他默认/当前版本字面量同步为 4.2.1；保留旧版本显式覆盖和 `validate_only` 语义。

> 实施时先跑 `rg`/`Select-String` 列出所有 `4.2.0`/`2.15.4-go` 引用，只改“默认/当前”含义，不把回退样例、历史注释、旧版本兼容测试误改。

### 3.3 文档与发布说明

12. `.env.example`、`README.md`
    - 默认版本改 4.2.1；回退说明改为 `ZCODE_CLIENT_VERSION=4.2.0`（必要时仍可回退 4.1.2）；更新 4.2.1 核验摘要、证据链接、发布版本说明链接。
13. `docs/releases/v2.15.5-go.md`（若版本号变更则同名替换）
    - 说明默认从 4.2.0 切到 4.2.1、复用 3191 档案、静态核验范围、未改协议与数据层、镜像/二进制、升级与回滚方式（环境变量回退 4.2.0 或镜像回退 v2.15.4-go）。
    - **只写已实际完成的验证**；分支 CI 通过后填入准确 run 编号/提交 SHA；不声称未做的真机端到端或灰度。
14. `docs/implementation-zcode-4.2.1-adaptation-20261216.md` 与 `docs/analysis-zcode-v4.2.1-project-impact-20261216.md`
    - 把分析报告、实施记录纳入本次提交；实施记录写清改动面、远端 CI、发布结果。
    - tag 后如需回写发布成功信息，另做 docs-only 后续提交；不移动 tag。

## 4. 实施与发布顺序

1. 从 `b140985` 建 `codex/zcode-4.2.1-adaptation`，确认只带本任务相关改动（现有大量未跟踪 docs 不要 `git add -A`，只按路径加入本任务文件）。
2. 提交 1：`feat(适配): 支持显式选择 ZCode 4.2.1`（映射 + 测试 + CI）。
3. 提交 2：`feat(默认): 将 ZCode 客户端版本切至 4.2.1`（默认值 + 文档 + 版本号 + 发布说明）。
4. 本地只做允许的检查：`gofmt`、`git diff --check`、静态引用扫描；**不运行** `go test`/竞态/前端测试（按 AGENTS.md，由远端执行）。
5. 推分支到 `origin`，用 `gh run watch` 等该提交完整 `ci.yml` 通过；失败则读远端日志修复、推送复验。
6. 确认分支 CI 通过后，打并仅推送版本标签（建议 annotated tag，与现有 tag 风格一致）、触发 `release.yml`；用 `gh run watch` 等待**同一提交**的 release validate、5 平台二进制构建、镜像构建全部成功。
7. 核对正式 Release：附件 5 个（linux/darwin amd64+arm64、windows amd64）、发布说明、tag SHA；核对 GHCR `ghcr.io/fujunchao/zcode2api-plus:2.15.5-go` 与 `latest` 已更新及 linux/amd64+arm64 平台。
8. 发布后仅做文档回写（CI run、镜像摘要、Release URL），推送分支；如需部署生产，另按部署流程并获明确授权。

## 5. 验收与风险控制

| 门禁 | 通过条件 |
|---|---|
| 静态检查 | 无残留错误默认；`gofmt` 干净；diff 只涉及本任务文件 |
| 分支 CI | 当前提交完整 `ci.yml`（含 test、frontend、cross-build、docker、Compose 默认/回退断言）通过 |
| 发布 | `release.yml` 的 validate 在同一 tag 提交重新通过；5 个附件与 GHCR 镜像成功发布 |
| 发布核对 | tag SHA = 已验收提交；Release 附件完整；镜像两个 tag 可见 |

**残余风险：** 4.2.1 的版本号本身尚未经过真实 Z.AI 端点探针；结论依据是 4.2.1 与 4.2.0 的默认文案逐字节相同、协议构造未变。上游是否对版本串本身另有校验，静态无法证明。

**回滚（无需迁移）：** 运行中回退只需设置 `ZCODE_CLIENT_VERSION=4.2.0`（或 `4.1.2`）并重建容器；整个镜像回退用 `ghcr.io/fujunchao/zcode2api-plus:2.15.4-go`。默认 4.2.1 仍复用 3191 文案，回退不涉及数据变更。

## 6. 已确认决策

1. 版本号采用 **`v2.15.5-go`**。
2. 按静态证据直接实施并发布，**不额外等待隔离真机探针或灰度**；残余风险与回滚方式见 §5。

确认时间：2026-12-16。
