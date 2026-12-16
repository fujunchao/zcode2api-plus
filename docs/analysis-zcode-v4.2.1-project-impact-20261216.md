# ZCode 4.2.1 完整逆向与 zcode2api-plus 影响分析

- 核查日期：2026-12-16（Asia/Shanghai）
- 本机样本：`D:\Programs\ZCode`，产品版本 **4.2.1.11467**（包版本 4.2.1），构建提交 `87f28184`，构建时间 `2026-12-14T06:50:35.961Z`；NTFS 创建时间显示本批文件于 2026-12-16 09:49–09:50 落盘，mtime 保留为 12-14 15:13。
- 对比基线：4.2.0.11320，构建 `f472766a`，构建时间 `2026-12-07T08:31:33.756Z`。
- 项目基线：分支 `codex/zcode-4.2.0-adaptation`，HEAD `b140985e07d17f16541c6ee245e15ee4409448d0`。
- 分析性质：纯静态、只读；未启动/执行 ZCode、未读取 AppData 或项目 `data/`、未连接线上服务器、未改产品代码、未运行自动化测试。
- 后续（2026-12-16）：已发布并部署 `v2.15.5-go`；生产容器以 4.2.1 身份完成单次真机探针 HTTP 200。部署与验证记录见 [实施记录](implementation-zcode-4.2.1-adaptation-20261216.md) §5；本文静态结论保持不变。
- 证据目录：`.local/zcode-v421-audit-20261216/`（原始哈希、脚本、机器可读差分、五份专项报告）。

## 0. 结论

**ZCode 4.2.1 没有破坏性协议变化，不需要为了本机客户端升级而修改服务器上的 Docker 镜像、反代配置、API 路由、模型清单或 `ZCODE_CLIENT_VERSION`。** 本地 ZCode 继续使用现有 Docker API 地址与 Key 即可。

| # | 判断 | 依据 |
| --- | --- | --- |
| 1 | Z.AI 出站端点、API 路径、模型集合、供应商目录未变 | 4.2.0→4.2.1 两份 `zcode-builtin.json` 逐字节相同；CLI API 路径探针 0 变化、模型 ID 117→117 同集合；桌面归一化 URL/API 路径 0 增删 |
| 2 | Anthropic 请求构造未变 | `createModelRequestAttributionHeaders`、`anomalyGuardHeaderValueOf`、`convertToAnthropicMessagesPrompt`、`AiSdkModelExecution`、`createStreamTextOptions`、`runGenerateText`、`runStreamText` 归一化 AST 相同；`anthropic-version`、`ai-sdk/provider-utils/4.0.27`、`ai-sdk/anthropic/3.0.81` 计数相同 |
| 3 | 默认 system 文案和桌面上下文未变 | 独立静态重建 4.2.0 与 4.2.1：三块 35 / 1,233 / 4,564 B，Desktop Context 1,100 B，全部逐字节相同；可选 total-tokens 版 4,615 B、中文语言提醒 484 B 也相同 |
| 4 | 唯一直接相关的行为修复是重复输出守卫触发时主动中止在途请求 | 4.2.1 CLI 新增 `createModelStepAbortScope`；`onDetected → $.abort()`，`runModelTextRequest` 改用子 `signal`，`finally{$.dispose()}`；随后仍按原路径重发 |
| 5 | 其余更新主要是本地 UI/CLI 权限/CUA/记忆/遥测与工作流状态；其中自动继续与恢复模型可能改变请求时机或模型选择，启用记忆/工作流时 `tools`/system 内容也会变大，但不改 API 契约 | 22 条更新日志均无新增/改名的对外 HTTP 端点或请求/响应字段；22 条中 14 条代码实证、4 条间接、4 条未定位（见 §5） |
| 6 | 既有差异仍在：`x-zcode-anomaly-guard` 仍被本项目丢弃 | 归因函数与两个固定值未变；项目对 `x-zcode` 前缀一律丢弃后重建固定头/归因头，同步与异步路径都不出站该头（见 §6.4） |
| 7 | **不要仅因本机升级就把服务器 `ZCODE_CLIENT_VERSION` 设为 4.2.1** | 默认值仍为 4.2.0；精确映射尚无 `4.2.1`，单独改会命中 legacy `3.16.x` 并报警；本轮已证实 4.2.1 文案与 4.2.0/3191 相同，但版本切换仍应走独立变更、远端 CI 与隔离探针 |

> 本报告为最终版；相对起草阶段的校正（“桌面 URL 103→103”“连接测试不再上报 host”“团队席位对所有套餐生效”等）见 §8。

## 1. 样本、基线和方法

| 项 | 4.2.0（基线） | 4.2.1（本机） |
| --- | --- | --- |
| 包版本 / 构建 | 4.2.0.11320 / `f472766a` | 4.2.1.11467 / `87f28184` |
| 构建时间（UTC） | 2026-12-07T08:31:33.756Z | 2026-12-14T06:50:35.961Z |
| `minCompatibleVersion` | 4.2.0 | 4.2.1（仅客户端探测远程 Source Server 的兼容门禁，与本项目模型 API 无关） |
| `resources/app.asar` | 388,975,364 B / `102f6bfa…a213a506` | 389,107,495 B / `38617e26ec69dc92c448d32209fc02cd29e09718b173f9aabf09885059335aa4` |
| `resources/glm/zcode.cjs` | 16,107,431 B / `cef22d5b…69357c9b` | 16,198,741 B / `9241ffb15cec3daeea518936fe6ce9d64fb9963b51b9c6c9f006a3773eeb0f31` |
| `config/provider/zcode-builtin.json` | 304,989 B / `dbceb694…b4ece55` | 同左，逐字节相同（revision 53） |
| Electron / Chromium / Node | 44.7.0 / 152.0.7977.130 / 24.21.0 | 相同（仅重签名/重建戳，运行时未升级） |

采用的方法（详细脚本与数据均在证据目录）：

1. **安装包全成员哈希差分**：ASAR 31,962→31,963 个成员；外置资源 3,560 条；根级原生文件 21 个。基线为 4.2.0 的已保存哈希快照。
2. **CLI 全量符号 AST 归一化差分**：Acorn 8.16.0，作用域绑定归一化 + keepNames 标签还原；覆盖 33,460→33,631 个符号；再对变化符号做字符串/成员/数字常量行为面比较（33,299 个符号归一化后完全相同）。
3. **CLI 字面量探针与静态系统提示词重建**：82,484→82,848 个唯一字符串；按白名单 AST 解释重建提示词（不执行客户端代码）。
4. **桌面端结构差分**：解包并逐个校验 4,252/4,252 个 `out/` 文件对 manifest，0 不符；旧/新 562 个 JS 配对做函数级比较；全量扫描 URL、API 路径、`zcode:*` 通道、头名、环境变量、MIME、provider 枚举与模型请求特征串。
5. **外置资源与原生文件的 PE/节级比较**：46 个变化文件的节哈希、证书、时间戳、清单归属；根级 8 个原生文件。
6. **项目源码触点审计**：逐行核对默认值/档案/归因/取消传播/请求上限/入口路由/部署文件，见 `project-impact/project-touchpoints.md`。

## 2. 差分规模（完整性证明）

| 对象 | 基线 | 4.2.1 | 变化 |
| --- | --- | --- | --- |
| ASAR 全成员 | 31,962 | 31,963 | 同路径内容变化 41；路径增 2,657 / 删 2,656；**配对后真实增 1 / 删 0** |
| `out/` 文件（不含 node_modules） | 4,251 | 4,252 | 内容变化 23（含 5 个构建时间戳）；重命名配对 2,656；trueAdded 1 |
| CLI 符号 | 33,460 | 33,631（+171） | 归一化未变 33,299；变化 154；新增 178；删除 7；原哈希改名 30,794 |
| 变化符号行为面 | — | — | 154 个中 38 个字符串/成员/常量面完全相同（基本只是打包改名），116 个有真实字面量/成员变化 |
| 外置资源（3,560 文件） | 3,560 | 3,560 | 46 个哈希变化，0 增 0 删 |
| 根目录原生文件 | 21 | 21 | 8 个变化：6 个 DLL 纯重签名、`ZCode.exe` 仅版本资源、卸载器仅资源/overlay |

桌面 2,657 个新增路径几乎全是内容哈希变化的 renderer/language chunk 文件名。按同字节、同扩展名+语义基名、同目录相似度配对，**2,656 对全部配平**；唯一真新增 `out/renderer/assets/asterisk-DeN4iHsW.js`（229 B）只是旧 `asterisk` 图标实现被拆成「实现 + re-export 壳」的净 +1 文件，不是新功能。

CLI 154 个变化中大部分集中在本地 Agent 功能：记忆索引自动生成/防误写与重定位（新增 40+ 符号）、工作流额度自动继续、Shell 解析器重写、git 权限目录、思考时长持久化、UTF-8 截断识别、团队 key 归属与连通性错误归因。**这些是真实行为变化，但除下节所列外均不改变模型线协议。**

外置 46 个变化中：34 个 PE 为纯重签名（去签名后节哈希与旧版相同）；4 个仅构建时间/PDB；7 个是 CUA/Node REPL 脚本与文档/构建标识；1 个是 CLI 主包。**原生可执行逻辑无变化**；真实增量在 JS 工具脚本。

> `asarIntegrityMismatch=34` 是 17 个 unpacked 原生文件各记 size+sha256 的结果，与 4.2.0 同值；由重签名引起，不是新异常。

## 3. 线协议逐维核对（核心）

### 3.1 端点、域名与目录

- CLI URL 集合：`protocol-probe.json` 中只增/只删 URL 均为空；API 路径 90 个值**0 变化**。`zcodePlanAnthropicBaseUrl = ${origin}/api/v1/zcode-plan/anthropic` 与 `https://zcode.z.ai` 仍在原处；本项目上游 `https://zcode.z.ai/api/v1/zcode-plan/anthropic/v1/messages` 未变。
- 桌面：绝对 URL 138→138（模板归一化 106→106，+0/−0）；API 路径 59→59（含 renderer 61→61）；`zcode:*` 通道 197→197；请求头名 8→8；环境变量 52→52；MIME 324→324。原始字符串差异均为压缩变量改名。
- 内置目录 `config/provider/zcode-builtin.json` 两版同 SHA-256（revision 53）：`zai-api`、`account:zai-individual-coding-plan`、`account:zai-team-coding-plan` 仍为 `anthropic-messages` + `https://api.z.ai/api/anthropic` + `[GLM-5.4, GLM-5.3, GLM-5.3-Flash]`。整份目录无 `headers`/`params`/`x-zcode`/`anthropic-version` 字段。4.1.2→4.2.1 的模板 34→37、MiniMax-M4、Google 协议等全部发生在 4.2.0，**不是 4.2.1 新增**。
- 注意：`resources/glm/provider/zcode-builtin.json` 是 revision 30 的遗留副本（mtime 2026-10-12，不在安装清单，自 4.0.0 未变）；桌面主进程读 config 版，独立运行 CLI 时 bundled 解析会优先命中旧副本。这是既有路径行为，不是 4.2.1 回归；不影响 Docker 网关。

### 3.2 请求头与归因

- 归因构造函数 `createModelRequestAttributionHeaders` 两版归一化 AST 哈希相同：`094c657b09953ac1…`，长度均 435 B；`anomalyGuardHeaderValueOf` 均为 `79e000110c29b2ee…`，值集合仍只有 `repetition_loop_resend`、`repeated_tool_result_reminder`。
- `anthropic-version`、`anthropic-beta` 字面量计数不变；`ai-sdk/provider-utils/4.0.27`、`ai-sdk/anthropic/3.0.81` 仍各出现一次。
- CLI 的 14 个 x-zcode 头名值集合 0 变化；**没有新增请求头**。`x-zcode-anomaly-guard` 仍只在待发送标记非空时带上，4.2.1 没有新增第三种取值。
- 桌面 8 个请求头名相同；桌面端不构造模型请求（仍以 `GLM_BINARY_PATH` 拉起 `app-server --stdio`，版本 0.13.3，`.zcode/cli/config.json`，两版逐字一致）。

### 3.3 请求体与流转换

归一化 AST 完全相同的协议/流函数包括：`convertToAnthropicMessagesPrompt`（13,808→13,805 B，仅源码字节差异，AST 同）、`AiSdkModelExecution`、`createStreamTextOptions`、`runGenerateText`、`runStreamText`、`projectRequestHistory`、`toWellFormedModelRequest`、`buildProviderRequestMessages`、`applyModelRequestAuth`、`DefaultStreamTextResult`、`classifyModelFailure`、`createModelStatusSink`。`metadata.user_id` 仍由 `{device_id, account_uuid:"", session_id}` 生成，字段集合无变化。

`runModelTextRequest` 有真实变化，但只在**本地流事件记录**：新增 `closeOpenReasoning` 辅助，在 text/tool 事件到达或结束时补发 `reasoning_end`，给 reasoning 块记 `endedAt`；最终把结束时间交给持久化。它改写的是本地事件记录/思考时长，不是 Anthropic 请求体或 SSE schema。`runModelBackedTurnStepImpl` 的变化是下节的子 AbortController 与模型恢复逻辑；`runRegularTurnLoop` 主要是把重复工具/待处理状态迁移到 `turnRequestState`，并新增“首个请求前消费等待通知”的分支（条件性地改变 messages 内容/顺序，不新增或删除模型请求字段）。

### 3.4 系统提示词与档案

独立按白名单静态重建（未执行客户端）4.2.0 与 4.2.1，结果逐字节相同，且与项目 `zcode_system_3191.json` 匹配：

| 内容 | 字节 | SHA-256 前 16 位 | 两版关系 |
| --- | ---: | --- | --- |
| system 块 0（CLI Prefix） | 35 | `7779642ea44a4696` | 相同 |
| system 块 1（Identity） | 1,233 | `aac4ba4cc7b555b3` | 相同 |
| system 块 2（dynamic） | 4,564 | `929856d5f112c283` | 相同 |
| Desktop Context | 1,100 | `39a1e86c93452c01` | 相同 |
| 可选 total-tokens 版 dynamic | 4,615 | `36458a63d41391f6` | 相同 |
| 中文回复语言提醒 | 484 | `0c9a64b0c3e099b2` | 相同（哈希见证据） |

因此，若未来把 `ZCODE_CLIENT_VERSION` 声明为 4.2.1，**文案上可以复用 3191 档案**，不需要新 JSON。本轮没有修改映射或默认值。

> **动态 Memory 段的例外（重要）**：以上是未启用 `memoryRoot` 时的默认三块。配置了 `memoryRoot` 后，CLI 会在 system 中额外注入 `source:"memory", injectionTarget:"system"` 的 Memory 段；`buildMemoryContent` 由 4.2.0 的 2,153 B 改为 4.2.1 的 5,403 B（静态重建的默认样例文本 2,044→5,216 字符、2,052→5,240 字节，非默认变体 1,821→4,179 字符），从单段正文改为 `[Current Memory]` / `[Memory History]` 两段式，`MEMORY.md` 改为由记忆文件生成的索引并禁止手改。`buildMemoryExtractionPrompt`（1,703→1,985 B）、`workflowDeliveryGuidance`（4,707→4,919 B）也更新。这仍是客户端自带的 system 内容：前两块未变，所以 JWT 路径的 `callerBlocksMatchOfficial` 只检查前两块后即保留整份调用者 system（`internal/upstream/capabilities.go:62-83`；API Key 账号本来就不重建 system）。网关不需要改，但启用记忆的 4.2.1 会话发往上游的 system 会明显更长，且可能收到旧规则替换通知（`memory_update`）。

### 3.5 模型与版本门禁

- CLI 模型 ID 形态字面量 117→117，无新增/删除；GLM-5.4、GLM-5.3、GLM-5.3-Flash 均在。项目白名单仍为三项，无需改。
- `minCompatibleVersion=4.2.1` 由 `createCompatibilityManifest` 生成；CLI 的 `evaluateSourceServerCompatibility` 与桌面 host 的 `zcode:source-server` 探测用它判断远程开发机/ZCode Source Server 是否需升级。**不是模型 API 的最低版本门槛**，本项目任何 Go 代码都不读取该字段。

## 4. 4.2.1 主要行为变化及其影响

### 4.1 重复输出守卫触发时中止在途请求（唯一直接相关）

4.2.0 的 `createModelStepRepetitionGuard` 只在回调里抛出重复错误，外层 `turnAbortSignal` 未中止，SDK/HTTP 层未必立刻停止当前流。4.2.1 的链路为：

1. 新增 `createModelStepAbortScope(turnAbortSignal)`：创建子 `AbortController`，监听外层 turn signal；提供幂等的 `abort(reason)`，`dispose()` 解绑。
2. 模型步骤处 `$ = createModelStepAbortScope(e.turnAbortSignal)`，守卫收到 `onDetected: zt => $.abort(zt)`。检测到重复时先中止子信号，再抛原重复错误。
3. `runModelTextRequest` 收到的是 `$.signal`，不是 `turnAbortSignal`；`finally` 调用 `$.dispose()`。
4. 异常被捕获后 `recordRepetitionLoopFailure` 仍按原逻辑记录告警、设置待发送标记并重发（最多 `repetitionLoopMaxResends`，默认 2）。重发仍可能带 `x-zcode-anomaly-guard`。

证据：`cli-diff/cli-symbol-diff.json`（`createModelStepAbortScope` 新增；`createModelStepRepetitionGuard` 增 `onDetected`；`runModelBackedTurnStepImpl` 增 `abort/dispose/signal`）；`cli-diff/impact-summary.json`（归因函数 AST 同、重试/检测器未变）。

**对网关的含义：** 客户端会比以前更早断开当前 `/v1/messages` 流，然后以独立新请求重发。项目侧的同步入口已把 `r.Context()` 经 `RunMessages→http.NewRequestWithContext→attemptCtx→watchdog.Context()` 传到 `client.Do`；客户端断连被归类为 `client_canceled`，**不冷却账号、不换号、不重试**，并计入 `requeststats.Canceled`。客户端重发是新入站请求，不是网关的内部重试。

**仍未确认：** 外层 Nginx/Caddy 是否及时传递客户端断连；上游对已取消请求的计费/权益处理。若日志出现 `canceled=true` 但上游仍长时间运行，先检查外层反代的 SSE 转发/断连传播。

### 4.2 工作流额度自动继续、恢复模型与请求时机

- 4.2.1 新增 `quotaResume` 运行状态（`off/resetAt/resumeAt/spent/lastAuto`），持久化在 run journal；CLI 新增 `dynamic_workflow.quota_resume.*` 调度与 `createRunQuotaAutoResumeSwitch`，桌面新增 `setWorkflowRunAutoResume` RPC、提醒卡与开关。关闭自动继续会持久化 `off:true`，重启仍保持；开启时在 `resetAt+60s` 后可能自动恢复/重发工作流请求。
- 自动恢复时新增 `resumeModel = quotaStopModel`（停住时的 provider/model），runtime 选择 `pinnedModel ?? resolvedModel ?? resumeModel`。日志所说的“恢复后推理档位变化”未找到 `reasoningLevel` 字段级修改，直接证据只能证明恢复了原模型（模型选择随之变化）；`reasoning` 是否变化属间接。
- 对反代：协议不变；会看到按重置时间出现的工作流请求，以及恢复时 `model` 可能回到停住时的模型。若关掉自动继续，就不会有这部分自动重发。网关的模型白名单仍只接受现有三项，新增/未知模型 ID 会 400。

### 4.3 模型不可用错误展示

- CLI `testModelConnectivity` 现在通过状态回调捕获 `model_request_failed` 的最后 HTTP 状态码；新增 `attachLastAttemptStatusCode` 在取消/超时但已有响应时补上 `statusCode`；错误使用 `model_request_cancelled` 等更细分类。
- 桌面 `createProviderSettingsConnectivityTester` 返回 `failureReason`，新增 `classifyModelConnectivityFailure`；renderer 新增 17 类 `zcode.error.modelFailure.*` 与“打开模型设置”等恢复动作。
- **未发现新增自动预检请求点**：`testModelConnectivity` 的 renderer 调用点仍为 3，host 实现与主动探测字符串/调用次数均无新增。可证实的是错误归因/展示增强，不是新的 HTTP 探测链路。

### 4.4 连接测试遥测地址

4.2.1 新增遥测事件 `model_provider_config_result`，携带 `base_url_host` 经 `sanitizeProviderTelemetryHost` 清洗：localhost/私网/IP/无点内网名变为 `local` / `private_network` / `ip_address` / `private_host` 分类；**公网自定义域名仍会上报 hostname**，但不再含完整 URL、路径、查询串。连接测试的 HTTP 请求本身未变。这不是网关配置问题。

### 4.5 团队席位密钥归属

桌面/CLI 新增 `useApiKeyUserId`、`normalizeSeatId`、`isUsableTeamProjectKey`：客户端复用 `zcode-team-api-key` 时必须通过 `useApiKeyUserId === customerNumber` 归属校验，避免拿他人席位 key。`teamKeyOwnerCheckApplies` 只对 `family === "bigmodel"` 生效，**Z.AI 线路不走该 owner 校验**。这是客户端向 Z.AI 管理接口选/建 key 的修复，不是本项目入站 API 契约变化。

### 4.6 其他本地变化

- **会话撤销/重做**不是纯内存 UI：本地 SQLite 新增迁移 `0012_task_organization_revisions`（pinned/archived revision 列与触发器）及 host 历史状态机；仍然只在本地 host/DB，无新 API/通道。
- **CUA**：`computer-use-client.mjs` 与 `windows-helper.js` 修正观察树/告知块重复追加，新增网页输入 `value_commit: unverified` / `possibly_sent` 保守提示，`setValue/typeText` 透传 `strategy`，前台输入校验前移与 fail-closed 桩。`node-repl-host` 另含 UTF-8 跨 chunk 解码修复（StringDecoder）。这些会改变工具结果文本，不改 `/v1/messages` schema。注意本机 Windows `ax_native.node` 未见 `elementInWebArea` 符号，网页 `value_commit` 分支在 Windows 可能不触发，属安全降级。
- **记忆**：除日志提到的目录匹配修复外，4.2.1 还包含明显的记忆索引自动化改动（`MEMORY.md` 改由工具生成、禁止手改、自动 reconcile、旧格式迁移等，新增 40+ 符号），会改变本地记忆注入内容与工具输出，但不改线协议。
- **模型可见工具与提示词**：新增工具 `SetWorkflowAutoResume`（参数 `run_id`+`enabled`，`shouldDefer:true`）；当会话启用动态工作流工具集时，请求体 `tools` 数组会多这一项（这是工具定义变化，不是 Anthropic envelope 变化）。`workflowDeliveryGuidance` 与 Memory 相关提示（`buildMemoryContent`、`buildMemoryExtractionPrompt`、旧规则替换通知）也会改变模型看到的文本；启用记忆/工作流时请求体和 system 内容因此可能变大。
- **Shell/git/编码**：`git -C`/`cd` 只读白名单仅限当前仓库（realpath+`.git` inode）；Shell 解析器重写（ANSI-C 引号、算术、heredoc）对应引号卡死；文件/日志采样按截断边界流式判 UTF-8；Linux 只在 AppImage 条件删除子进程继承的 `ARGV0`。都属本地客户端行为。

## 5. 更新日志 22 条逐项归类

| # | 更新项 | 代码证据强度（关键位置） | 对 Docker 反代的影响 |
| --- | --- | --- | --- |
| 1 | 会话撤销与重做 | 实证：host `enqueueSessionHistory/readSessionUndoState/advanceSessionHistory`；SQLite 迁移 0012；`CmdOrCtrl+z/y` | 无；本地 DB/UI |
| 2 | 用量上限暂停提醒卡 | 实证：CLI `quotaResumeView/quotaStopResetAt`、`dynamic_workflow.quota_resume.*`；i18n `chat.workflow.quota.*` | 无协议；自动继续会产生新请求 |
| 3 | 关闭自动继续、重启保留 | 实证：`quotaResume.off` journal 持久化、`createRunQuotaAutoResumeSwitch`、`setWorkflowRunAutoResume` | 无协议；关闭后不再自动发 |
| 4 | 已有资源包时隐藏购买入口 | **未定位**：`resourcePackage/purchase/showPurchase` 计数相同，无对应新 i18n | 仅 UI，不涉及项目 |
| 5 | Windows 默认打开方式 | **未定位**：app JS 无文件关联改动；可能在安装器/原生层 | 仅 Windows 本地，Linux Docker 无关 |
| 6 | 团队套餐误用他人席位密钥 | 实证：`isUsableTeamProjectKey`/`teamKeyOwnerCheckApplies`/`normalizeSeatId`；仅 bigmodel | 客户端选 key；不改本项目账号池/入站契约 |
| 7 | 重复回复拦截后未及时中止 | **实证（直接）**：`createModelStepAbortScope`、`onDetected→abort`、子 signal、`finally dispose` | **相关**：更早 client abort，随后独立重发；网关已透传取消且不冷却账号 |
| 8 | 会话中消息偶发停止刷新 | **未定位**：renderer 多 bundle 重建，无对应 i18n | 若为本地渲染则无 API 影响 |
| 9 | 模型不可用需先发消息才见报错 | 实证：失败分类/状态码附加、`failureReason`、`modelFailure` UI；无新增自动预检调用证据 | 无协议；错误展示更细，401/403/402/429/5xx 文案不同 |
| 10 | CUA 观察重复、中文乱码、过时提示 | 间接：`computer-use-client.mjs` 观察去重/提示；`server.js` StringDecoder UTF-8 修复 | 无；工具结果文本变化 |
| 11 | CUA 填表后提示是否生效 | 实证（资源）：`value_commit=unverified`→未验证提示；`possibly_sent` 保守提示 | 无；模型可见工具回执更保守 |
| 12 | 特定引号写法导致命令解析卡住 | 间接：CLI 新 ANSI-C 引号/算术/heredoc 解析符号，旧解析器移除 | 无；本地 CLI 权限解析 |
| 13 | 日志导出/文件读取中文截断 | 实证：main `readFileSample {sample,cut}`、`TextDecoder stream:true`、`detectTextFileEncoding(sample,cut)` | 无；本地编码 |
| 14 | git 切换目录仅限当前仓库 | 实证：CLI `planGitInvocationDirectories`/`isSameRepository`/`repositoryIdentity`/`realpathOrUndefined` | 无；本地命令自动批准范围收紧 |
| 15 | 连接测试上报不含自定义服务地址 | 实证：新增 `model_provider_config_result` 事件 + `sanitizeProviderTelemetryHost` | 仅遥测；私网归类别，公网 hostname 仍上报，无 HTTP 变化 |
| 16 | 草稿目录缺失时新建任务失败 | 实证：renderer `project.directory-required` 换 draftId 重试；host ENOENT/ENOTDIR | 无；本地存储 |
| 17 | 窄窗口供应商菜单显示 | **未定位**：CSS/bundle 变化大，未隔离 | 仅 UI |
| 18 | 切换会话/重启后思考时长显示 | 实证：CLI `persistReasoningParts` 写 `startedAt/endedAt`、`hydrationReasoningDurationMs`；删除 `durationFewSeconds` | 无；本地记录/显示（`reasoning_end`/`endedAt` 只是本地事件） |
| 19 | 大型工作流图子任务/箭头显示不全 | 间接：CLI `boundPhaseArrows/phaseArrowsOf` + renderer 工作流组件变化 | 仅本地展示/截断 |
| 20 | 自动恢复后推理档位变化 | 间接：`resumeModel=quotaStopModel`、`pinnedModel` 回退；**未找到 reasoningLevel 字段改动** | 无协议；恢复时模型可能回停住时模型 |
| 21 | 记忆目录与项目匹配 | 实证：host `resolveProjectMemoryKey/sanitizeProjectSlug/knownRank`；CLI 记忆索引/reconcile 40+ 符号 | 无协议；本地 memory 上下文变化 |
| 22 | Linux 启动子进程环境变量 | 实证：main `buildDesktopChildBaseEnv` 仅 Linux AppImage 删除 `ARGV0` | 仅本地 Linux 客户端；Docker 无关 |

统计：代码实证 14 条、间接 4 条（10/12/19/20）、未定位 4 条（4/5/8/17）。未定位不等于不存在，只表示本机 Windows ASAR/资源里没有可隔离的证据。

## 6. 对本项目部署链路的影响

### 6.1 无需改动的部分

- 请求路径保持：本地 ZCode Agent → 外层反代（若有）→ Docker zcode2api-plus → Z.AI。
- 无需重建镜像、换卷、换端口、改 Compose、改 Nginx/Caddy、改模型白名单、改 `/v1/messages`/`/v1/chat/completions`/`/v1/responses` 路由或 API Key。`Dockerfile` 不设 `ZCODE_CLIENT_VERSION`；默认值由 Go/Compose 提供。
- 全局限流/上限不变：入口请求体 16 MiB（`cmd/zcode2api/main.go:59`，`MaxBytesReader`），请求头 64 KiB，非流式成功响应 16 MiB，SSE 预缓冲 12 s / 64 KiB；4.2.1 没有体量契约变化。若用大附件仍要额外核对外层反代限额。
- 模型白名单仍为 `glm-5.3-flash`、`GLM-5.3`、`GLM-5.4`（`internal/gateway/classify.go:373`）；目录与模型 ID 集合未变。

### 6.2 `ZCODE_CLIENT_VERSION` 的当前状态与建议

- Go 默认与 Compose 默认均为 `4.2.0`：`internal/config/config.go:639`、`docker-compose.yml:58`。`4.2.0` 已登记 → 3191（`internal/config/zcode_system_profile.go:77`，提交 `caa23eb` 加入，`9136577` 切默认）。
- `4.2.1` **尚未登记**；单独把环境变量改为 `4.2.1` 会得到 `(legacy 3.16.x, exact=false)`，启动横幅/摘要告警。对 JWT 账号，网关合成的 system 会回落到 legacy；对 API Key 账号，system 不强制重建但版本头/UA 已是未核验的 4.2.1。`probe` 也按 legacy 汇总。
- 本项目声明的上游客户端版本与本机 ZCode UI 版本**相互独立**；本地客户端发来的 `X-ZCode-App-Version: 4.2.1` 会被网关固定头覆盖为 `4.2.0`。没有“本机升了就必须改服务器”的关系。
- 生产建议：**保持已核验的 `4.2.0` 默认/覆盖值**。若线上 `.env` 或容器环境显式钉住了版本，确认不是误设的 `4.2.1`，并通过启动日志确认 `system_profile_exact=true`。本轮没有连接生产，实际值未知。
- 本轮新增证据已经证明 4.2.1 的默认文案与 4.2.0 逐字节相同，所以“登记 4.2.1 → 3191”技术上具备了文案依据；但它仍是一项**独立变更**：至少补精确映射、默认/映射测试、文档，按 AGENTS.md 推工作分支跑完整 CI，再用隔离账号与隔离实例探针验证，才考虑是否切换默认。无需在本次仅因客户端更新而做。

### 6.3 取消传播与可观测性（对应 §4.1）

- 同步入口：`/v1/messages` 把 `r.Context()` 交 `RunMessages`（`gateway/handler.go:67`）；`/v1/chat/completions`、`/v1/responses` 同。引擎用 `http.NewRequestWithContext(ctx, ...)` 创建上游请求，再经 `BeginProxyAttempt` 的 `WithValue` 与 `firstByteWatchdog` 的 `WithCancelCause` 派生；断连沿该链到达 `client.Do`（约 `gateway/engine.go:515,534,564-566,577`）。
- 取消分支（`engine.go:597-607`）只记 `client_canceled`（`last_error_kind=`），不冷却、不换号、不消耗重试预算；交付阶段 `finishDelivery` 的 `!isClientGone(ctx)` 守卫跳过断流计数/额度刷新；若上游已交完整终值，usage 仍按既有口径计。
- 可观测字段：入口结束事件 `canceled=true`、上游尝试 `err_kind=canceled`、账号 `last_error_kind=client_canceled`、`requeststats` 的 `Canceled/Failed` 计数。客户端重发是新请求（新 `Total`），不是旧请求 `Retries`。
- 现有回归只读核对：`internal/gateway/engine_test.go:1136` 的 `TestClientCancelDoesNotCoolAccount` 存在（本轮未运行）；另见 `requeststats` 取消计数、`TestAbortedDeliveryStillCountsFinalUsage` 等。测试不能替代对线上外层反代断连行为的检查。
- `/async/v1/messages` 走另一套票据生命周期（`context.WithoutCancel` 建后台任务，`streamTicket` 在客户端断开时 `releaseTicket` 取消）；同样不冷却账号、取消不增重试。ZCode 的标准模型调用不走该异步接口。

### 6.4 既有差异：`x-zcode-anomaly-guard` 仍被丢弃

4.2.1 的归因函数/标记集合未变，重复重发仍可能带 `x-zcode-anomaly-guard`。本项目对入站 `x-zcode*` 前缀一律丢弃，再写固定头与 5 个归因字段（`request.go:536-547`、`521-523`、`attribution_snapshot.go:56-88`）；同步三入口共用引擎，异步只把 5 个归因字段冻结进快照、出站传 `nil` 来头。因此该标记在同步/异步路径都不会到 Z.AI。

这是从 4.2.0 延续的已知代理差异，不是 4.2.1 新引入的问题。没有受控证据证明 Z.AI 是否依据该头改变解码/计费；**不建议仅因更新日志立刻开放**。若真实流量复现重复退化，再单独评估：只允许两个固定 token，严格去重排序、拒绝未知值；需要同时改同步 `Attribution` 与异步 `AttributionSnapshot`（目前只 5 字段，`validAttributionValue` 还明确拒绝逗号），并补合法/非法值、换号重试保留、异步重放回归。不要开放任意 `x-zcode-*` 透传。

### 6.5 其他既有注意点

- `/v1/responses` 仍是无状态转换器、拒绝非空 `previous_response_id`；本轮 ZCode 侧的改变不涉及该入口，但 4.2.1 代码没有证据显示 ZCode 改用 Responses API。
- 本项目此前已知的指纹差异（UA runtime 段写 `runtime/node.js/24` 而真实客户端写 `v24.21.0`；不发 `x-zcode-session-features`）并非本轮引入。
- 自动继续开关、CUA `value_commit`、记忆索引等改变的是本地客户端行为/上下文内容，不是网关应该代做的功能。

## 7. 建议

1. **本次不部署任何变更。** 本地 ZCode 4.2.1 继续指向现有 Docker API 地址与 Key；服务器保持 4.2.0 上游声明与现有 Compose/镜像。
2. **确认生产生效版本**：只看 `docker compose config`/容器环境（是否有人把它设成 4.2.1）与启动日志的 `system_profile_exact=true`；不要仅凭本机客户端版本判断。
3. **观察新增取消流量**：升级后若重复输出被拦截，日志应能解释为新请求 + 旧请求取消；若 `canceled=true` 增多但上游耗时未下降，再查外层反代。不要把取消当账号故障或触发冷却。
4. **若未来要让服务器声明 4.2.1**：单独提交 `4.2.1 → 3191` 精确映射和测试（文案已同），按发布门禁跑完整 CI 与隔离探针；未完成前绝不应只改环境变量。
5. **若决定透传 anomaly-guard**：先做隔离账号受控验证，再按 §6.4 的同步/异步成对改造；否则维持现状。
6. **本地体验侧**：升级后如使用工作流自动继续，确认开关与重启保留行为；CUA 填表提示是保守回执，不应被理解为由网关负责保证页面提交成功。

## 8. 对起草阶段判断的校正与补强

| 需校正/补强点 | 核实结论 |
| --- | --- |
| “桌面归一化 URL 模板 103→103” | 未能复现该计数；本口径为 106→106（含 renderer 174→174），**0 增删**的结论成立。 |
| “4.2.1 在模型步骤增加独立 AbortController，桌面端也有相关变化” | Abort 作用域是 **CLI** 新增；桌面 `AbortController` 193→193，未新增取消/重复守卫；桌面只新增 `model_request_cancelled` 连通性分类。 |
| 默认 system 相同不等于所有 system 末端都不变 | 默认三块与 Desktop Context 逐字节相同；但配置 `memoryRoot` 后动态 Memory 段由约 2.05 KB 增至约 5.24 KB，`buildMemoryExtractionPrompt`、`workflowDeliveryGuidance` 也变；不能把默认口径推广到所有 system。 |
| “会话撤销/重做是本地 UI 状态” | 低估：有本地 SQLite 迁移 0012 与 host 状态机，仍不影响 API。 |
| “连接测试不再上报自定义服务地址” | 新增 `model_provider_config_result` 只上报经清洗的 `base_url_host`；私网/本地/IP 变分类，公网域名仍保留 hostname（无 path/query）。 |
| “模型不可用对应连通性预检” | 未发现新增自动预检调用；可证实的是错误分类、状态码附加与 UI 展示/恢复动作。 |
| 更新看似只改本地 UI，CLI 请求工具集不变 | 新增模型可见工具 `SetWorkflowAutoResume`、新增 Memory 提示段与工作流交付指导，启用相应功能时请求 `tools`/system 内容会变化；协议字段本身未变。 |
| “团队套餐修复” | owner 校验只对 BigModel 系生效，Z.AI 线路不经过该检查；它不是本项目账号池逻辑。 |
| “Linux 子进程环境修复” | 不是通用环境修复：只在 Linux + 打包 + AppImage 且 execPath 位于 APPDIR 时删除 `ARGV0`。 |
| “Windows 文件关联、已有资源包隐藏购买入口、CUA 观察修复等均已在桌面证实” | 前两项在可读 ASAR/脚本中未定位；CUA 的实际证据在**外置资源** `computer-use-client.mjs` / `windows-helper.js`，不在 `app.asar` 的 `out/`。 |
| 把包内 mtime/12-14 发布日期当作本机安装日期 | 12-14 是包内 mtime/构建日期；本机 NTFS 创建时间显示文件主要在 12-16 09:49–09:50 落盘。 |

## 9. 覆盖边界与未决问题

- 本轮没有运行任何 Go/Node/前端测试（按 AGENTS.md 本地不做自动化测试）；所有测试结论为只读源码核对。网关取消传播的最终验收仍应是远端 CI 与必要的隔离环境验证。
- 没有连接生产服务器，未读取实际 `.env`/容器环境/`data/`，也未检查外层 Nginx/Caddy 配置与超时/缓冲/断连传播。
- 没有做 ZCode 4.2.1 → 外层反代 → Docker 网关 → Z.AI 的真实端到端请求；没有真机触发重复退化来观察上游取消与重发。
- 本机样本是 Windows x64 包，Linux 客户端修复只能从共享代码/配置推断，未直接检查 Linux 安装包；Windows 文件关联由安装器/系统层负责，未定位。
- 4.2.0 外置资源没有完整内容副本，只有哈希清单；CUA/Node REPL 的部分 4.2.1 增量只能用 4.1.2 副本对照，`server.js` 的个别小项不能硬归属到某一版。
- 更新日志 4 条（#4/#5/#8/#17）未在本地包中定位；它们不影响主结论，但不能写成“已证实修复”。
- `x-zcode-anomaly-guard` 的上游语义仍未知；这是本轮唯一可能影响代理链路功能的已知差异，需要受控流量才能决策。

## 10. 证据索引

均位于 `.local/zcode-v421-audit-20261216/`：

| 内容 | 路径 |
| --- | --- |
| 样本清单、哈希、全量差分 | `snapshot-v421.json`、`audit-summary.json`、`full-package-comparison-v420-to-v421.json` |
| CLI 全量 AST/行为面差分与影响摘要 | `cli-diff/cli-symbol-diff.json`、`cli-diff/behavior-surface.json`、`cli-diff/impact-summary.json`、`cli-diff/protocol-probe.json` |
| CLI 专项报告（含符号附录与逐项差异） | `cli-diff/cli-impact.md`、`cli-diff/system-byte-comparison-421.json`、`cli-diff/memory-system-comparison.json` |
| CLI 独立提示词重建（本报告对齐验证） | `protocol/system-byte-comparison.json`、`protocol/reconstruct-system-static.cjs` |
| 桌面端结论与机器证据 | `desktop-diff/desktop-impact.md`、`changed-files.json`、`endpoint-inventory.json`、`provider-enums.json`、`structure-diff.json`、`request-surface.json` |
| 外置资源/目录/原生结论与证据 | `catalog-diff/catalog-impact.md`、`catalog-420-to-421.json`、`pe-changed-analysis.json`、`binary-section-byte-diff.json`、`zai-outbound-evidence.json` |
| 项目源码触点与部署核对 | `project-impact/project-touchpoints.md`、`project-impact/touchpoints-evidence.ps1` |
| 更新日志逐条归因 | `changelog-audit/changelog-map.md`、`changelog-audit/changelog-evidence.json` |

原始可复跑脚本同目录保留；取证均未执行安装包或客户端。
