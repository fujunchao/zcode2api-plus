# ZCode 4.2.3 升级与网关优化实施方案（已确认执行）

2026-12-29 · 基线 `e4497ec`（v2.15.6-go）· 目标版本 **v2.15.7-go** · 分支 `codex/zcode-4.2.3-adaptation`

> 本文是动手前的方案；2026-12-29 已确认采用 A（默认不公布 GLM-5.3、保留 new-api 映射），版本号 `v2.15.7-go`。实施记录见 [implementation-zcode-4.2.3-adaptation-20261229.md](implementation-zcode-4.2.3-adaptation-20261229.md)。

## 一、结论摘要

1. **默认客户端声明切到 4.2.3**：精确登记 `4.2.3 → 3191`，Go 默认值、Compose、示例环境、启动摘要测试与 CI 同步；4.2.3 只走静态逆向结论，发版后必须在 154 做单账号真机探针。
2. **三项兼容优化**：Responses 工具回图保留图片块；请求体超限返回 413；Chat/Responses 把上下文超限结束原因转成调用方可识别的失败或 `length`。
3. **GLM-5.3 处理**：2.15.1 的动态权益逻辑已让生产 `GLM-5.3` 请求直接 400 并给出替代模型；本轮建议新增 `ZCODE_ENABLED_MODELS`，默认只公布 `glm-5.3-flash,GLM-5.4`，管理端不再出现 GLM-5.3 的「可能已下架」卡片；支持清单与请求白名单仍保留 GLM-5.3，Coding Plan 部署可用环境变量一键加回。
4. **不改** `x-zcode-anomaly-guard` 既有丢弃策略、不提高 16 MiB 上限、不引入自动压缩或整轮重放；无数据库迁移。

## 二、已核对的现状

| 项 | 结果 |
|---|---|
| 本机客户端 | 4.2.3.14219 / `156d9bef`，构建 2026-12-29T02:05:10Z；`app.asar`、`zcode.cjs` 哈希见分析文档 |
| 4.2.3 默认 system | 35 / 1,233 / 4,564 B 与桌面上下文 1,100 B，静态重建与 4.2.1、3191 档案逐字节一致 |
| 4.2.3 协议 | 无新增 HTTP 路由、无新增模型请求头；SDK 字面量仍 `ai-sdk/provider-utils/4.0.27`；`ZCode.exe` 内 Electron/44.7.0 与 4.2.1 核验时一致（运行时 Node 24） |
| 项目当前默认 | `ZCODE_CLIENT_VERSION` 默认 4.2.1（[config.go](../internal/config/config.go#L644)），映射只登记到 4.2.1（[zcode_system_profile.go](../internal/config/zcode_system_profile.go#L77)） |
| 生产 154 | `zcode2api` 2.15.6-go healthy；70 个 `zai/jwt` 活跃账号，额度快照全部只有 `glm-5.4` 与 `glm-5.3-flash`，无 `GLM-5.3`、无停用/归档 |
| new-api | 渠道 4 `zcode2api` 的 `model_mapping` 已是 `{"glm-5.3":"GLM-5.4","glm-5.4":"GLM-5.4"}`，本地 agent 走 new-api 时 `glm-5.3` 已自动落到 GLM-5.4 |
| 2.15.1 已有兜底 | `/v1/models` 按权益公布；确定性不可用返回 `400 model_not_available` 并建议替代模型；管理端卡片区分「可能已下架」与「未刷新」 |

当前管理端截图里的 GLM-5.3 卡片正是 2.15.1 的「可能已下架」提示：功能上请求已经不会打上游，但模型仍在支持清单里，所以管理端仍渲染它。

## 三、变更清单

### 3.1 4.2.3 默认适配

- [zcode_system_profile.go](../internal/config/zcode_system_profile.go#L77)：精确枚举加入 `4.2.3` → 3191；注释写明 2026-12-29 本机 4.2.3.14219 / `156d9bef` 静态核验、未做真机探针。
- [config.go](../internal/config/config.go#L644)：`ZcodeClientVersion` 默认改 `4.2.3`；[profile.go](../internal/config/profile.go#L175) UA 注释同步；`AppVersion` 改 `2.15.7-go`。
- [docker-compose.yml](../docker-compose.yml#L58)、[.env.example](../.env.example#L98)：默认改 4.2.3，回退说明改 `4.2.1`。
- CI [ci.yml](../.github/workflows/ci.yml#L331)：Compose 默认与显式 4.2.3 都断言为 4.2.3；保留 4.2.1 / 4.2.0 / 4.1.2 回退用例。
- 测试同步：`version_env_test.go`（默认、显式当前、UA 覆盖）、`version_test.go`（默认版本断言）、`zcode_system_profile_test.go`（4.2.3 精确命中；`4.2.2`、`4.2.3.14219` 继续回落 legacy）、`internal/upstream/system_profile_3191_test.go`（4.2.3 文案逐字节相等、来源头与 UA）、`system_profile_test.go` 版本-档案表。
- 文档：`docs/implementation-zcode-4.2.3-adaptation-20261229.md`、`docs/releases/v2.15.7-go.md`、README 版本段。

### 3.2 优化一：Responses 工具结果保留图片块

**现状**：[responses.go](../internal/openai/responses.go#L185) 的 `function_call_output` 固定生成一个 text 块；[functionCallOutputText](../internal/openai/responses.go#L351) 把无 `text` 的 `input_image` 等对象整体 JSON 序列化，长 Base64 会被当成文本送入模型。

**改法**：

- 新增 `responsesToolResultBlocks(output)`：字符串与旧对象形态保持当前文本行为；数组按顺序逐块转换：
  - `input_text` / `output_text` / `text` → Anthropic `text` block；
  - `input_image` + `image_url` → 复用 [imageURLToBlock](../internal/openai/convert.go#L264) 生成 `image` block（data URL → base64；http(s) → url）；缺少 `image_url`（如只有 `file_id`）明确返回转换错误；
  - `input_file` 与未知块类型 → 有界占位文本，绝不把 `file_data` / Base64 序列化进正文。
- `function_call_output` 分支改用上述函数，`tool_result.content` 保留块顺序；并行工具调用、`tool_use_id` 绑定与相邻消息合并逻辑不动。
- 测试（`internal/openai/responses_test.go`）：文本 + 图片 + 文本交错保序；仅图片；data URL 媒体类型与 Base64 字节在模拟上游请求体中断言；`file_id` 报错；`input_file` 不泄露数据；旧字符串/数组用例继续通过。
- 说明：`custom_tool_call_output` 仍不在本轮范围（当前转换循环对 `custom_tool_call` 也未支持，单补输出会产生无配对 `tool_result`），在报告与测试注释中保留已知限制。

### 3.3 优化二：请求体超限返回 413

**现状**：[main.go](../cmd/zcode2api/main.go#L59) 全局 16 MiB；四个模型入口（[messages](../internal/gateway/handler.go#L39)、[chat](../internal/openai/handler.go#L40)、[responses](../internal/openai/responses.go#L426)、[async](../internal/asyncpool/pool.go#L135)）把任何解码错误都写成 400「请求体不是合法 JSON」。

**改法**：

- 在 gateway 包提供 `IsBodyTooLarge(err)`（`errors.As` 识别 `*http.MaxBytesError`）与 `WriteBodyTooLarge(w)`：413，`error.type = error.code = request_too_large`，message 含 16 MiB 上限与「媒体预算 40 MiB、整包上限 16 MiB」的排查提示。
- 四个入口先判超限再回 400；畸形 JSON、非法编码仍为 400；超限时不触达上游。
- `maxBodyBytes` 保持 16 MiB 不动（避免内存/并发/重复序列化风险）。
- 测试：四个入口各发超限合成体（利用 `http.MaxBytesReader` 小上限构造）断言 413、`request_too_large`、上游调用次数 0；既有畸形 JSON 用例仍为 400；`main_test.go` 的 limitBody 用例保留。

### 3.4 优化三：上下文超限结束原因

**现状**：Chat 的 [mapStopReason](../internal/openai/respond.go#L102) 只识别 `max_tokens`，`model_context_window_exceeded` 落入 default → `stop`；Responses 的 [responsesCompletion](../internal/openai/responses.go#L276) 只识别 `max_tokens`，否则 `completed`；流式分别在 [stream.go](../internal/openai/stream.go#L283) 与 [responses_stream.go](../internal/openai/responses_stream.go#L352) 收尾。

**改法**（只认明确信号，不做自动摘要/重放）：

| 场景 | 处理 |
|---|---|
| 原生 `/v1/messages` | 不变，`stop_reason` 原样透传 |
| 上游 HTTP 4xx 已带 `context_length_exceeded` 等 | 既有透传已保留原 JSON，补回归用例锁定 |
| 非流式 Chat/Responses，`model_context_window_exceeded` 且输出为空 | `400`，`error.code = context_length_exceeded`、`type = invalid_request_error`，message 提示压缩会话后重试 |
| 非流式 Chat/Responses，已有正文/思考/工具调用 | 200 保留内容：Chat `finish_reason = length`；Responses `status = incomplete`、`incomplete_details.reason = model_context_window_exceeded` |
| 流式，尚未输出任何内容 | 不发正常 finish：Chat 发错误 chunk（`code = context_length_exceeded`）并结束；Responses 发 `response.failed`（`error.code = context_length_exceeded`） |
| 流式，已有内容/工具调用 | Chat 正常 finish 但 `finish_reason = length`；Responses `response.incomplete`；不伪造成功，也不丢弃已出内容 |
| `max_tokens` / 真实过载 / 客户端取消 / 传输中断 | 现有语义不变 |

- Chat 编码器新增「是否已输出内容」与 `stopReason` 记录；Responses 用现有 `stopReason` 与 item 数判断；上下文超限错误事件由编码器直接收尾并返回 nil，避免引擎误记断流/账号失败。
- 测试：Chat/Responses 非流式与流式 × 空/仅推理元数据/有正文/有工具调用；`max_tokens` 与 `model_context_window_exceeded` 分开；上游 400 代码保留；`custom` 未知 stop_reason 仍走默认。

### 3.5 GLM-5.3 从 Start Plan 下架的处理（建议方案）

**目标**：生产账号池全部是 Start Plan，不再提供 GLM-5.3；管理端不应再显示 GLM-5.3 的「请求会直接失败」卡片，本地 agent 也不应被引导到它。

**建议**：新增 `ZCODE_ENABLED_MODELS`（默认 `glm-5.3-flash,GLM-5.4`）：

- `AvailableModels`（支持清单 + 请求白名单）仍保留三个模型：已有 `GLM-5.3` 权益的 Coding Plan/API Key 部署、以及直接请求 `GLM-5.3` 的调用方仍能得到确定性的 `400 model_not_available` 与替代模型建议。
- 新增 `PublishedModels()`：按 `ZCODE_ENABLED_MODELS` 从 `AvailableModels` 中过滤，默认排除 `GLM-5.3`；用于 `/v1/models`、管理端 `model_quotas`、替代模型建议与「仅支持」文案。
- 生产 70 个账号无 GLM-5.3 权益，`/v1/models` 仍只返回 `glm-5.3-flash` 与 `GLM-5.4`；管理端卡片只剩这两张。
- 保留 new-api 渠道 4 的 `glm-5.3 → GLM-5.4` 映射（已存在，无需改生产配置）：本地 agent 继续发 `glm-5.3` 时仍由 new-api 映射为 `GLM-5.4` 成功。
- Coding Plan 部署若需要 GLM-5.3，设置 `ZCODE_ENABLED_MODELS=glm-5.3-flash,GLM-5.3,GLM-5.4` 即可，无需改代码或重构镜像。
- 同步 [examples/pi-models.json](../examples/pi-models.json)：移除 GLM-5.3（或标注需显式启用），README / [client-compatibility.md](client-compatibility.md) 说明默认集合与恢复方法。
- 测试：`PublishedModels` 默认两模型、环境覆盖、未知项忽略、空值回退全集；`EntitledModels` / `SuggestedModels` / `/v1/models` / 管理端 `model_quotas` 只按公布集合；`ModelAllowed` 仍接受 `GLM-5.3` 并走确定性 400。

**备选（需要你选）**：

- **A（推荐，上面的方案）**：默认不公布 GLM-5.3，支持清单与白名单保留；管理端卡片消失，new-api 映射继续兼容旧 agent。
- **B**：保持现状（继续显示 GLM-5.3 卡片），只在 README/示例中强调 Start Plan 已无该模型。
- **C**：在 A 基础上，再给网关加 `ZCODE_MODEL_ALIASES=GLM-5.3=GLM-5.4`，让**直连网关**的 `GLM-5.3` 请求也自动落到 GLM-5.4；默认关闭、生产可选开。注意这会让响应里的 `model` 变成 GLM-5.4，并可能掩盖客户端配置错误，需你确认是否要。

### 3.6 明确不做

- 不改 `x-zcode-anomaly-guard`（继续丢弃）；不开放任意 `x-zcode-*` 透传。
- 不提高 16 MiB 请求体上限；不引入网关侧自动压缩/整轮重放。
- 不改 `/workflow`、撤销重做、待办、静默轮提醒、Git 面板等客户端本地功能；桌面与服务器链路的边界见分析文档。
- 不改 `frontend/src`；管理端卡片减少由 `model_quotas` 数据驱动，不需要重建 `frontend/dist`。

## 四、实施与提交拆分

分支：`codex/zcode-4.2.3-adaptation`（从当前 `e4497ec` 切出）。建议提交：

1. `feat(适配): 支持显式选择 ZCode 4.2.3`（映射 + 配置测试 + 注释）
2. `feat(默认): 将 ZCode 客户端版本切至 4.2.3`（默认、Compose、.env、CI、版本测试）
3. `feat(网关): Responses 工具结果保留图片块`
4. `fix(网关): 请求体超限返回 413`
5. `fix(兼容): 上下文超限结束原因映射为可识别失败`
6. `feat(模型): 启用模型集合默认排除 GLM-5.3`
7. `chore(release): 准备 v2.15.7-go`（版本号、发布说明、实施记录、README）

每步只改相关文件；不提交 `.local/`、`temp/` 与其他未跟踪文档。分析文档 `docs/analysis-zcode-v4.2.3-project-impact-20261229.md` 随本轮提交。

## 五、验证与发版

1. **本地**：`gofmt`、逐文件差异检查；按仓库规范不在本机跑 `go test` / 构建。
2. **分支 CI**：推送分支后等待 `ci.yml` 全绿（test / test-race / test-repeat / frontend / docker / sdk-compat / newapi-compat / windows / workflows / cross-build）。
3. **发版**：CI 绿后在发布提交打 tag `v2.15.7-go` 并推送；等待 `release.yml` validate + build + image 全绿；核对 5 个 Release 附件、GHCR `2.15.7-go` 与 `latest`、Release 正文来自 `docs/releases/v2.15.7-go.md`。
4. **生产部署（154，mcp ssh）**：
   - 变更前：记录容器健康、`/meta=2.15.6-go`、镜像 digest；备份 `docker-compose.yml`（带时间戳）。
   - 只把 Compose 镜像标签改 `2.15.7-go`；不传 `ZCODE_CLIENT_VERSION`（沿用镜像默认 4.2.3）。因 `docker compose up -d` 曾超过 30 秒，使用后台 job 并轮询，避免命令中断造成空窗。
   - 验证：容器 healthy、RestartCount 0、`/meta=2.15.7-go`；启动日志 `version=4.2.3 version_status=valid system_profile=3.19.1 system_profile_exact=true upstream_user_agent_override=false`。
   - 真实探针：`probe --db /data/accounts.db --model glm-5.3-flash` 与 `--model GLM-5.4` 各一条，确认 200；确认 `GLM-5.3` 请求返回 400 且 `upstream_attempts=0`。
   - `GET /v1/models`（用容器内网关密钥，不打印密钥）应为 `glm-5.3-flash`、`GLM-5.4`；管理端 `model_quotas` 不再含 `GLM-5.3`。
   - `/v1/responses` 工具回图：用本机生成的不含敏感信息的合成 PNG（图片内随机短码）走 `function_call_output.output[].input_image`，确认模型读出短码；同图走普通用户消息作对照。
   - 413：构造 >16 MiB 的合成请求体，确认 413 `request_too_large` 且无上游尝试。
   - 上下文超限流/非流式：以 CI 单测为准；生产不做昂贵的大上下文请求，日志观察 `context_length_exceeded`。
   - new-api 链路：核对渠道 4 mapping 仍为 `glm-5.3→GLM-5.4`；如条件允许发一条经 new-api 的 `glm-5.3` 极小请求确认成功。
   - 观察 15–30 分钟的容器日志与错误率；无异常则收口记录到实施文档。

## 六、回滚

- 镜像回滚：Compose 标签改回 `2.15.6-go`，`docker compose up -d`；无数据库迁移。
- 版本回退：临时 `ZCODE_CLIENT_VERSION=4.2.1`（或 4.2.0）并重建；4.2.3 增删只影响声明与档案选择。
- GLM-5.3 公布集合回退：`ZCODE_ENABLED_MODELS=glm-5.3-flash,GLM-5.3,GLM-5.4`。
- 413 与 Responses 图片改为纯新增分支/转换，回滚镜像即恢复旧行为；上下文超限仅在明确 `model_context_window_exceeded` 时改变，回滚即恢复 `stop/completed`。

## 七、待确认

1. GLM-5.3：按 **A（默认不公布 GLM-5.3、管理端卡片消失、new-api 映射保留）** 实施，还是选 B/C？
2. 是否接受上述 7 个提交与 `v2.15.7-go` 版本号？
3. 生产测试是否沿用 154 现有账号池做两条真机探针 + 一条工具回图 + 一条 413（均使用合成内容）？

确认后我再切分支写代码；未确认前不动任何实现。
