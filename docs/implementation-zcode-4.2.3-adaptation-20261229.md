# ZCode 4.2.3 默认版本适配与网关兼容修复实施记录

日期：2026-12-29（Asia/Shanghai）；分支 `codex/zcode-4.2.3-adaptation`；基线 `e4497ec`（v2.15.6-go）；目标版本 **v2.15.7-go**。

## 1. 依据

- 分析报告：[ZCode 4.2.3 对服务器 Docker 网关与本地 Agent 的影响](analysis-zcode-v4.2.3-project-impact-20261229.md)。
- 实施方案：[ZCode 4.2.3 升级与网关优化实施方案](plan-zcode-4.2.3-adaptation-20261229.md)（用户确认采用 A：默认不公布 GLM-5.3、保留 new-api 映射）。
- 本机样本：`D:\Programs\ZCode` 4.2.3.14219 / `156d9bef`；`ZCode.exe`、`app.asar`、`zcode.cjs` 哈希与证据 `.local/zcode-v423-audit-20261229/` 一致。
- 4.2.3 静态结论：默认三块 system（35 / 1,233 / 4,564 B）与 Desktop Context（1,100 B）与 4.2.1、3191 档案逐字节一致；模型请求 SDK 常量仍 `ai-sdk/provider-utils/4.0.27`；无新增 HTTP 路由或模型请求头。

## 2. 改动

### 2.1 默认客户端切到 4.2.3

- `internal/config/zcode_system_profile.go`：精确枚举加入 `4.2.3 → 3191`；`4.2.2`、`4.2.3.14219` 等近似版本继续回落 legacy 并告警。
- `internal/config/config.go`、`internal/config/profile.go`：`ZCODE_CLIENT_VERSION` 默认 `4.2.3`；UA 注释与示例同步。
- `docker-compose.yml`、`.env.example`：默认 4.2.3；回退说明改为 4.2.1 / 4.2.0 / 4.1.2。
- `.github/workflows/ci.yml`：Compose 默认与显式 4.2.3 断言为 4.2.3；保留 4.2.1 / 4.2.0 / 4.1.2 回退用例；新增 `ZCODE_ENABLED_MODELS` 默认与覆盖断言。
- 测试：`internal/config/version_env_test.go`、`version_test.go`、`zcode_system_profile_test.go`、`internal/upstream/system_profile_3191_test.go`（`Test3191AliasFor423`、`Test423ExplicitVersionHeadBodyPairing`）、`internal/upstream/system_profile_test.go`。
- `AppVersion` → `2.15.7-go`；README 版本说明同步。

### 2.2 Responses 工具结果保留图片块

`internal/openai/responses.go`：

- 新增 `responsesToolResultBlocks`，`function_call_output.output` 为数组时逐块转换：`input_text` / `output_text` / `text` → Anthropic text block；`input_image` + `image_url` → 复用 `imageURLToBlock` 生成 image block；`input_file` 与未知块 → 有界占位文本。
- `tool_result.content` 保留图片/文本原顺序、`tool_use_id` 与并行工具归并关系；不再把无 `text` 的块序列化成 JSON 文本。
- 缺少 `image_url` 的 `input_image`（如只有 `file_id`）明确返回转换错误。
- `custom_tool_call_output` 本轮仍按已知限制忽略（当前转换循环也未支持 `custom_tool_call`，单补输出会产生无配对 `tool_result`）。

测试：`internal/openai/responses_test.go` 新增图片块、顺序、`file_id` 报错、`input_file` 不泄露媒体、数组形态进入 `tool_result` 的断言。

### 2.3 请求体超限返回 413

- 新增 `internal/gateway/request_body.go`：`IsBodyTooLarge`（`errors.As` 识别 `*http.MaxBytesError`）与 `WriteBodyTooLarge`（413，`type`/`code=request_too_large`）。
- `internal/config/config.go` 新增 `MaxBodyBytes = 16 << 20`；`cmd/zcode2api/main.go` 的 `limitBody` 共用。
- 四个模型入口先判超限再回 400：`/v1/messages`、`/v1/chat/completions`、`/v1/responses`、`/async/v1/messages`。畸形 JSON 仍 400，超限不触达上游。
- 上限保持 16 MiB，不随客户端 40 MiB 媒体预算上调。

测试：`internal/gateway/request_body_test.go`、`internal/openai/body_limit_test.go`、`internal/asyncpool/body_limit_test.go`。

### 2.4 上下文超限结束原因

- 新增 `internal/openai/context_window.go`：识别 `model_context_window_exceeded`、`context_window_exceeded`、`model_context_exceeded`、`context_length_exceeded`、`prompt_too_long`；`messageHasContent` 把非空正文、非空推理文本与工具调用视为有内容。
- 非流式：空结果 → `400`，`error.code=context_length_exceeded`；已有内容 → Chat `finish_reason=length`，Responses `status=incomplete`、`incomplete_details.reason=model_context_window_exceeded`。
- 流式：空结果 → Chat 错误 chunk / Responses `response.failed`（`error.code=context_length_exceeded`）；已有内容 → Chat `finish_reason=length` / Responses `response.incomplete`。
- 原生 `/v1/messages` 不变；上游 HTTP 4xx 的原 JSON 继续透传；`max_tokens`、真实过载、客户端取消、传输中断语义不变。

测试：`internal/openai/context_window_test.go`（映射、Chat/Responses 流式空/有内容、非流式空/有内容、上游 400 错误码保留）。

### 2.5 GLM-5.3 默认不公布

- `internal/config/config.go` 新增 `ZCODE_ENABLED_MODELS`，默认 `glm-5.3-flash,GLM-5.4`。
- `internal/gateway/classify.go` 新增 `PublishedModels()`：按 `AvailableModels` 顺序过滤，未知项忽略，空值/全部未知回退完整支持清单。
- `EntitledModels`、`SuggestedModels` 只返回公布集合内的模型；`/v1/models` 与管理端 `model_quotas`、`models` 改用公布集合。
- `AvailableModels`（支持清单）与请求白名单不变：直接请求 `GLM-5.3` 仍得到 `400 model_not_available` 与替代模型建议（生产 70 个 Start Plan 账号无该模型权益）。
- 生产 new-api 渠道 4 的 `glm-5.3 → GLM-5.4` 映射保留，旧本地 agent 不受影响。
- `docker-compose.yml` / `.env.example` 增加 `ZCODE_ENABLED_MODELS` 默认值；README、`docs/client-compatibility.md`、`examples/pi-models.json` 同步（示例移除 GLM-5.3）。

测试：`internal/gateway/models_test.go`（默认两模型、环境覆盖、未知项、空值回退、公布过滤、仍允许请求 GLM-5.3）、`internal/adminapi/quota_summary_test.go`（管理端卡片按公布集合）。

## 3. 对外契约变化

| 位置 | 变化 |
|---|---|
| `GET /meta` / 启动摘要 | 版本 `2.15.7-go`；默认 `version=4.2.3`、`system_profile=3.19.1`、`system_profile_exact=true` |
| 四个模型入口 | 请求体超过 16 MiB：`413` + `error.type/code=request_too_large`（原为 400「请求体不是合法 JSON」） |
| `POST /v1/responses` | `function_call_output.output[]` 的 `input_image` 进入 `tool_result.content` 的 image block；`input_file`/未知块为有界占位文本 |
| Chat / Responses | 上下文超限空结果 → `context_length_exceeded` 错误；已有内容 → `length` / `incomplete`（不再默认 `stop` / `completed`） |
| `/v1/models`、管理端 `model_quotas`/`models` | 默认只含 `glm-5.3-flash`、`GLM-5.4`；可由 `ZCODE_ENABLED_MODELS` 覆盖 |
| 请求白名单 | 不变：仍接受 `GLM-5.3` 并以确定性 400 说明不可用 |

无数据库迁移；无需修改生产数据卷。

## 4. 验证记录

### 4.1 分支 CI

- 分支 `codex/zcode-4.2.3-adaptation` 提交 `866ea6a` 的 `ci` 工作流全绿（[run 52504262994](https://github.com/fujunchao/zcode2api-plus/actions/runs/52504262994)）：test、test-race、test-repeat、frontend、docker、sdk-compat、newapi-compat、windows-proxy-journal、workflows 与 5 平台 cross-build 全部成功。
- 首轮 [run 52503598190](https://github.com/fujunchao/zcode2api-plus/actions/runs/52503598190)（提交 `a534812`）的 test / test-race 失败：两处旧断言仍期望 `/v1/models` 含 GLM-5.3（`TestModelsEndpoint`、`TestDailyQuotaExpiryKeepsEntitlement`）；提交 `866ea6a` 对齐默认公布集合后复验全绿。

### 4.2 发布

- tag `v2.15.7-go` 指向 `b3847a8`；[release run 52505154749](https://github.com/fujunchao/zcode2api-plus/actions/runs/52505154749) 成功：validate 全绿、5 平台 build 成功、image 推送成功。
- Release 5 个附件已上传：`zcode2api-linux-amd64`、`zcode2api-linux-arm64`、`zcode2api-darwin-amd64`、`zcode2api-darwin-arm64`、`zcode2api-windows-amd64.exe`；镜像 `ghcr.io/fujunchao/zcode2api-plus:2.15.7-go`，digest `sha256:537272c608cf833619f1abb68a9bf08361d8c6942ddf5e4371ce6b9de7e712b5`，`latest` 可解析。

### 4.3 生产部署与验证（154）

- 变更前（2026-12-29 18:57 CST）：`zcode2api` 2.15.6-go healthy、restarts=0、镜像 `sha256:894a6d04…`、`/meta=2.15.6-go`；Compose SHA256 `94112fe4…`。
- 备份：`docker-compose.yml.backup-v2.15.7-20261229T110414Z`（SHA256 `94112fe4…`）；仅把镜像标签 `2.15.6-go → 2.15.7-go`，新 Compose SHA256 `6ad020f0…`；未改环境变量、数据卷或账号库。
- 拉取与重建：`docker compose pull` 28s；`docker compose up -d` 16s；容器 healthy、restarts=0、启动于 2026-12-29T11:04:54Z。
- 启动核验：`/meta={"version":"2.15.7-go"}`；启动摘要 `version=4.2.3 version_status=valid system_profile=3.19.1 system_profile_exact=true upstream_user_agent_override=false`。
- 真机探针：
  - `probe --model glm-5.3-flash --max-tokens 16`：`ok=true`、HTTP 200、2,746 ms。
  - `probe --model GLM-5.4`：16 / 64 token 与 `--effort low` 两次未得到非空正文或网络失败；改用 `--max-tokens 128`（不传 effort）成功：`ok=true`、HTTP 200、6,650 ms。GLM-5.4 为推理模型，小预算不保证正文，不是 4.2.3 回归。
- `GET /v1/models`：200，`["glm-5.3-flash","GLM-5.4"]`。
- 管理端 `/admin/api/status` 的 `model_quotas`：仅 `glm-5.3-flash` 与 `GLM-5.4`（各 accounts=70、snapshot_accounts=70），无 GLM-5.3 卡片。
- `POST /v1/messages model=GLM-5.3`：400 `model_not_available`，message 含「可能已下架」与「請改用 glm-5.3-flash、GLM-5.4」，未触达上游。
- 17 MiB 请求体：413 `request_too_large`（418 ms），未触达上游；普通请求不受影响。
- Responses 工具回图：`function_call_output.output[]` 含合成 PNG（短码 K7Q2）→ 200，模型回复 `K7Q2`（2,339 ms）；同图走普通用户消息对照 → 200，回复 `K7Q2`（1,946 ms）。
- new-api：渠道 4 的 `model_mapping` 仍为 `{"glm-5.3":"GLM-5.4","glm-5.4":"GLM-5.4"}`；经 new-api 发 `glm-5.3` 返回 200，响应 `model=glm-5.4`。
- 部署后短时日志观察：无 `ERR` / `panic` / 上游 5xx / 断流错误；容器内存约 460 MiB。

## 5. 回滚

- 镜像回滚：Compose 标签改回 `2.15.6-go`，`docker compose up -d`；无数据迁移。
- 版本回退：临时 `ZCODE_CLIENT_VERSION=4.2.1`（或 4.2.0）并重建。
- 公布集合回退：`ZCODE_ENABLED_MODELS=glm-5.3-flash,GLM-5.3,GLM-5.4`。
- 413、Responses 图片、上下文超限均为新增/收窄分支，回滚镜像即恢复旧行为。

## 6. 已知边界

- 4.2.3 为静态逆向结论；生产探针只覆盖单账号单请求，不等于官方客户端端到端或 24 小时灰度。
- 上下文超限的流式/非流式分支由单元测试与模拟上游覆盖，生产未构造真实大上下文请求。
- `custom_tool_call_output` 与 `custom_tool_call` 仍不支持；`previous_response_id` 仍 400。
- 外层反代（new-api/Nginx）对 413 与断连的传播未在本轮改动；生产测试覆盖直连网关与 new-api 映射。
