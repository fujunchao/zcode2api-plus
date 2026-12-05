# ZCode 4.1.2 身份适配实现记录（2026-12-05）

本文记录把伪装客户端身份从 ZCode 4.0.0 切到 4.1.2 的实际改动。逆向与真机证据见
[复核结论](D:/augment-projects/zcode2api-plus/.local/zcode-v412-audit-20261204/recheck-verdict-20261205.md)
与 [发版说明](releases/v2.15.2-go.md)。

## 改动清单

| 文件 | 改动 |
| --- | --- |
| `internal/config/zcode_system_profile.go` | `ZcodeSystemProfileForExact` 的 3191 分支加 `4.1.2`；档案常量注释补 4.1.2 核验段 |
| `internal/config/config.go` | `ZcodeClientVersion` 默认 `4.0.0` → `4.1.2`；注释补核验与回退说明；`AppVersion` → `2.15.2-go` |
| `docker-compose.yml` | `ZCODE_CLIENT_VERSION` 默认值 → `4.1.2` |
| `internal/config/version_test.go` | 默认版本守卫改为 4.1.2 |
| `internal/config/version_env_test.go` | 默认快照（version / UA）改为 4.1.2 |
| `internal/config/zcode_system_profile_test.go` | 映射表加 4.1.2（含首尾空格）；相邻 4.1.0/4.1.1/4.1.3 断为回落 |
| `internal/upstream/system_profile_3191_test.go` | 新增 `Test3191AliasFor412` |
| `internal/upstream/system_profile_test.go` | 版本用例表加 4.1.2 行 |
| `internal/config/profile.go` | 字段/UA 注释更新 |
| `internal/upstream/request.go` | 3191 档案注释补 4.1.2 |
| `internal/gateway/classify.go` | GLM-5.4 来源注释补 4.1.2 的随包目录与子智能体组合规则 |
| `README.md` | 默认版本说明与版本沿革 |
| `docs/releases/v2.15.2-go.md` | 新增发版说明 |

## 设计取舍

1. **不新增 4.1.2 专属 JSON 档案。** 三块 system 与 Desktop Context 与 3191 逐字节相同，
   复制一份内容相同的档案只会在下次上游微调时制造第二个漂移源（3.18.2 与 4.0.0 的处理方式一致）。
2. **仍用精确枚举，不用前缀/区间匹配。** `4.1.2` 单条登记，`4.1.0 / 4.1.1 / 4.1.3` 继续
   回落 legacy 并告警——未知版本静默复用旧文案正是 3.17.1 事故最难发现的一环。
3. **先补映射再切默认值。** 生产真机已证明「4.1.2 头 + legacy 文案 = 405/3012」，
   如果只改默认值不改映射，全量模型请求会立刻被打断。
4. **不动协议层。** 本轮重新核对的路径/域名/头/body 字段/SDK 版本字面量均无变化，
   唯一新增的 `X-Zcode-Session-Id` 只用于官方命令代理端点。

## 未纳入本次改动

- 客户端侧的 UTF-16 清洗、PDF 分页引用、PAT 相对 TTL 都是客户端行为，网关无需对应实现。
- 子智能体 Flash 组合规则在客户端按内置供应商资格解析，走反代的自定义供应商不触发。
- 未实现 OpenAI 文件输入（PDF/document）；这是独立产品能力，不由本次版本适配带动。

## 发布与部署验证（2026-12-05）

| 项 | 值 |
| --- | --- |
| tag | `v2.15.2-go` → `f2e06da062a107e67fd18a82efdc0f16a1fd47a9` |
| 工作分支 CI | run 47460975313（14 job 全绿） |
| release | run 47461569283（validate 14 job 全绿 + 5 二进制 + 镜像） |
| 镜像 | `ghcr.io/fujunchao/zcode2api-plus:2.15.2-go` digest `sha256:e5fb21b9…c93ed` |
| 部署前备份 | `/opt/1panel/apps/local/zcode2api/docker-compose.yml.bak_pre_2152_20261205_092918` |

生产验证结果：容器 healthy；`/meta` = `{"version":"2.15.2-go"}`；启动横幅 `zcode2api-plus v2.15.2-go`；
启动无版本未命中告警；默认 dry-run 为 `client_version=4.1.2` / `system_profile=3.19.1` / 三块指纹匹配；
探针 glm-5.3-flash 与 GLM-5.4 均 200；经 new-api 渠道 4 的 glm-5.4 非流式与流式（45 个 data 事件，正常 `[DONE]`）均正常；
重启后 3012/405 计数为 0；账号池 72/72 可用。

回退：compose 镜像改回 `2.15.1-go` 后 `docker compose up -d`，或设 `ZCODE_CLIENT_VERSION=4.0.0`（3191 档案保留）。

仍待观察：4.1.2 下的长流大响应、多轮工具往返、OpenAI Responses 入口与额度/领取等非模型端点。

