# ZCode 4.2.3 兼容性修复实施记录（v2.15.8-go）

日期：2026-12-29（Asia/Shanghai）；分支 `codex/zcode-4.2.3-compat-fixes`；基线 `de8378e`（v2.15.7-go）；目标版本 **v2.15.8-go**。

## 1. 背景与审查结论

独立审查对 `v2.15.6-go → v2.15.7-go` 提出 5 项问题，经对照 4.2.3 客户端与项目代码逐条核实，5 项均成立：

| 项 | 结论 | 依据 |
|---|---|---|
| P1-1 Responses 流式上下文超限无法触发自动压缩 | 成立，优先修 | `zcode.cjs` 的 `response.failed` 分支读 `response.incomplete_details.reason`；为空时 `rawFinishReason=error`，而 `createEmptyContextExceededError` 只认 `context_exceeded` 等集合。原实现只写 `error.code`。 |
| P1-2 工具结果转换内容丢失 | 成立，优先修 | 新数组分支只处理对象元素，字符串元素被跳过；旧 `functionCallOutputText` 会保留。单对象 image/file 仍走 JSON 序列化兜底。 |
| P2-1 已确定无权益仍公布模型 | 成立，修正边界后采纳 | 原 `EntitledModels` 为空时无条件回退全部公布模型，混淆「新装无快照」与「已有确定快照但均不含/已过期」。 |
| P2-2 流式业务失败被统计为成功 | 成立，采纳 | 编码器写错误事件后返回 nil，`finishDelivery` 走成功分支；`requeststats` 与引擎日志都会记成功。 |
| P3 启动摘要测试未覆盖默认版本 | 成立，采纳 | 原测试只显式覆盖 4.2.1，未覆盖未设置环境变量时的默认值。 |

## 2. 改动

### 2.1 P1-1 Responses 流式上下文超限

- `internal/openai/responses_stream.go`：空结果 + 上下文超限的 `response.failed` 同时写 `response.error.code=context_length_exceeded` 与 `response.incomplete_details.reason=context_length_exceeded`；前者供通用 OpenAI 客户端，后者供 ZCode 4.2.3 解析并进入 `ModelContextExceeded` 自动压缩路径。
- 测试：`TestResponsesStreamContextWindowEmptyBecomesFailed` 断言 `incomplete_details.reason`；新增仅推理元数据（thinking 文本为空）仍走 `response.failed` 的用例。
- 已有正文时仍走 `response.incomplete`（`reason=model_context_window_exceeded`），不误报，也不丢弃已交付内容。

### 2.2 P1-2 工具结果内容块

- `internal/openai/responses.go`：`responsesToolResultBlocks` 的数组分支支持字符串元素（保留为 text block）与对象元素混合；单对象若带 `type` 走同一内容块转换（图片/文件不再 JSON 序列化），无 `type` 的普通对象保留旧 JSON 文本兜底。
- 测试：`TestResponsesToolResultBlocksAcceptsStringArray`、`MixedArray`、`SingleObject`、`PlainObjectFallback`。

### 2.3 P2-1 `/v1/models` 空结果回退

- `internal/gateway/models.go`：`EntitledModels` 仅在 `SnapshotAccountCount(accounts)==0`（空池/尚未刷新/全归档）时回退公布清单；已有确定快照且过滤为空时返回空列表。
- 测试：`TestEntitledModelsFallsBackToFullList` 保留空池/无快照/空快照回退，新增「仅持有未公布模型」「公布模型均已到期」返回空列表。

### 2.4 P2-2 流式业务失败记账

- `internal/gateway/streamstate.go` 新增 `BusinessFailureError` / `NewBusinessFailureError` / `IsBusinessFailure`。
- `internal/gateway/engine.go` 的 `finishDelivery`：业务失败跳过 `RecordUpstreamTruncate`、线路回避与连击累计，但 `requeststats.Fail` 仍记为失败、日志记 `ReqErr`；`UsageComplete` 时照常累计用量。
- `internal/openai/stream.go` 与 `responses_stream.go` 在写出上下文超限错误事件后返回业务失败错误；`internal/openai/handler.go`、`responses.go` 的非流式空结果分支也同样返回。
- 测试：`TestContextWindowStreamIsBusinessFailureNotTruncation`（Chat/Responses 各一）断言 `requeststats.Failed>=1`、`Succeeded=0`、账号断流计数与线路回避为 0、`TotalInputTokens=5`。

### 2.5 P3 启动摘要与配置说明

- `cmd/zcode2api/client_config_summary_test.go` 新增 `TestClientConfigSummaryUsesDefaultVersion`，保留原 4.2.1 显式回退用例。
- `internal/config/config.go`、`.env.example`、README、`docs/client-compatibility.md` 明确：`ZCODE_ENABLED_MODELS` 只控制公布/展示与替代建议，**不是请求访问权限**；请求是否可用仍由账号权益与支持清单决定。

### 2.6 版本

- `AppVersion` → `2.15.8-go`。

## 3. 契约变化

| 位置 | 变化 |
|---|---|
| 流式 `POST /v1/responses` 空结果上下文超限 | `response.failed.response.incomplete_details.reason=context_length_exceeded`（新增）；`error.code` 保留 |
| 流式 `POST /v1/chat/completions` 空结果上下文超限 | 错误 chunk 不变；请求统计改为失败，不再计入成功 |
| `GET /v1/models` | 已有确定快照但无公布权益时返回空数组（原为回退默认模型） |
| `function_call_output.output[]` | 字符串元素保留；单对象 image/file 不再 JSON 序列化 |
| `GET /meta` | `2.15.8-go` |

无数据库迁移。

## 4. 验证记录

### 4.1 分支 CI

- 分支 `codex/zcode-4.2.3-compat-fixes` 提交 `53c27a6` 的 `ci` 工作流全绿（[run 52534431298](https://github.com/fujunchao/zcode2api-plus/actions/runs/52534431298)）。
- 首轮 [run 52533695572](https://github.com/fujunchao/zcode2api-plus/actions/runs/52533695572)（提交 `af8284b`）的 test / test-race 失败：三个编码器单测仍要求 `reencodeSSE` / `reencodeResponsesSSE` 返回 nil，未接受新增的业务失败错误；提交 `53c27a6` 调整断言后复验全绿。

### 4.2 发布

- tag `v2.15.8-go` 指向 `06bab4c`；[release run 52535391164](https://github.com/fujunchao/zcode2api-plus/actions/runs/52535391164) 成功：validate 全绿、5 平台 build 成功、image 推送成功。
- Release 5 个附件已上传；镜像 `ghcr.io/fujunchao/zcode2api-plus:2.15.8-go`，digest `sha256:e074686d2b9d69b9e4c35f0d2d28b1bc0f13a9b22ce19092a853d3e269898925`。

### 4.3 生产部署与验证

- 变更前（2026-12-29 22:00 CST）：`zcode2api` 2.15.7-go healthy、restarts=0、镜像 `sha256:537272c6…`、Compose SHA256 `6ad020f0…`。
- 备份：`docker-compose.yml.backup-v2.15.8-20261229T140038Z`（SHA256 `6ad020f0…`）；仅把镜像标签 `2.15.7-go → 2.15.8-go`，新 Compose SHA256 `88792c73…`；未改环境变量、数据卷或账号库。
- 重建后：容器 healthy、restarts=0、`/meta={"version":"2.15.8-go"}`；启动摘要 `version=4.2.3 version_status=valid system_profile=3.19.1 system_profile_exact=true upstream_user_agent_override=false`。
- 真机探针：`glm-5.3-flash` 200（1,285 ms）；`GLM-5.4`（账号 annlvt，`--max-tokens 128`）200（2,448 ms）。
- `GET /v1/models`：200，`["glm-5.3-flash","GLM-5.4"]`；管理端 `model_quotas` 仅这两项（各 accounts=70、snapshot_accounts=70），无 GLM-5.3。
- `POST /v1/messages model=GLM-5.3`：400 `model_not_available`，建议 `glm-5.3-flash、GLM-5.4`。
- 17 MiB 请求体：413 `request_too_large`（339 ms）。
- Responses 工具回图：合成 PNG（短码 K7Q2）经 `function_call_output.output[]` 发送 → 200，回复 `K7Q2`（2,543 ms）。
- P1-2 字符串数组：`function_call_output.output=["ALPHA-ONE","BRAVO-TWO"]` → 200，回复 `ALPHA-ONE BRAVO-TWO`（1,680 ms），两段均保留。
- 普通用户图对照：64/128/256 token 时 GLM-5.3-Flash 把预算耗尽在推理、最终文本为空（响应 `incomplete/max_output_tokens`，推理摘要中已读出 K7Q2）；512/1024 token 时 200 且回复 `K7Q2`。这是推理模型的小预算行为，不是网关回归。
- new-api：渠道 4 mapping 仍为 `glm-5.3→GLM-5.4`；经 new-api 发 `glm-5.3` 返回 200，响应 `model=glm-5.4`。
- 部署后日志无 `ERR` / `panic` / 上游 5xx / 断流错误；容器内存约 212 MiB。
- P1-1（ZCode 识别 `incomplete_details.reason`）与 P2-2（业务失败记账）由 CI 单测/模拟上游覆盖；生产未构造真实大上下文请求。

## 5. 回滚

- 镜像标签退回 `2.15.7-go` 并重建；无数据迁移。
- 行为回退点：`/v1/models` 空结果回退、流式业务失败记账均无持久化状态，回滚镜像即恢复。

## 6. 已知边界

- 生产端未构造真实大上下文请求；P1-1 由客户端解析行为 + 单测覆盖。
- `custom_tool_call(_output)` 仍不支持；`previous_response_id` 仍 400。
