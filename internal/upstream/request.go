// Package upstream 构造对 ZCode 上游的请求。
// 对应 Python 版 app/agent.py：按账号凭证选端点、组装请求头。
// 实际发送与流式透传在 internal/gateway。
package upstream

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/textproto"
	"regexp"
	"strings"
	"sync"

	"zcode2api/internal/config"
	"zcode2api/internal/model"
)

//go:embed zcode_system.json
var zcodeSystemJSON []byte

// 3.17.1 起的官方文案（CLI Prefix 去掉 "coding"、身份段首行改写、Harness 缩进变化）。
// 档案必须与 config.ZcodeClientVersion 成对选择：上游从 system 第 0 字节校验到
// 身份段末尾，只升版本不换文案会被判 405/3012
// （见 docs/analysis-zcode-3.17.1-405-incident-20261101.md）。
//
//go:embed zcode_system_3171.json
var zcodeSystem3171JSON []byte

// 3.18.0 的官方文案：三块静态 system（block1 不再带 Desktop Context 与连接换行），
// 并附桌面上下文原文供“用户环境提醒”装配。档案必须与 ZCODE_CLIENT_VERSION 成对选择。
//
//go:embed zcode_system_3180.json
var zcodeSystem3180JSON []byte

// 3.19.1 的官方文案：block0 / 身份段 / Desktop Context 与 3.18.0 逐字节相同，
// 但 block2 由 1,595 B 增至 4,564 B（新增 "# Finishing work" 与
// "# Memory, notes and feedback"）。档案必须与 ZCODE_CLIENT_VERSION 成对选择，
// 详见 docs/plan-zcode-3.19.1-upgrade-20261123.md。
//
// 4.0.0（2026-11-23 逆向核验）复用本档案：默认三块 system 与 Desktop Context
// 逐字节相同，故不新增 4000 JSON，只在 config.ZcodeSystemProfileForExact 里加
// 精确别名；详见 docs/implementation-zcode-4.0.0-profile-20261123.md。
//
// 4.1.2（2026-12-05 独立重建核验）同样复用本档案：三块 system 与 Desktop Context
// 与 4.0.0 逐字节相同，只在精确枚举里加别名；生产真机探针已证明「4.1.2 版本头 +
// 本档案文案」返回 200，而回落 legacy 文案会 405/3012。详见 docs/releases/v2.15.2-go.md。
//
//go:embed zcode_system_3191.json
var zcodeSystem3191JSON []byte

type zcodeDynamicSections struct {
	BeforeEnvironment string `json:"beforeEnvironment"`
	AfterEnvironment  string `json:"afterEnvironment"`
}

type zcodeSystemFile struct {
	Blocks          []any                `json:"blocks"`
	DynamicSections zcodeDynamicSections `json:"dynamicSections"`
	// DesktopContext 3.18.0 档案里的 # ZCode Desktop Context 原文（无可视化目录分支）。
	// 旧档案把该段直接拼在 block1 末尾，故为空；3.18.0 改由用户环境提醒拼接。
	DesktopContext string `json:"desktopContext"`
}

var (
	zcodeMu                 sync.Mutex
	zcodeCacheProfile       config.ZcodeSystemProfile
	zcodeCacheValid         bool
	zcodeStaticBlocks       []any
	zcodeDynamic            zcodeDynamicSections
	zcodeDesktopContextText string
)

// zcodeProfileSource 按档案取内嵌文案：3.19.1 / 3.18.0 / 3.17.1 走独立档案，其余沿用 legacy。
func zcodeProfileSource(profile config.ZcodeSystemProfile) []byte {
	switch profile {
	case config.ZcodeSystemProfile3191:
		return zcodeSystem3191JSON
	case config.ZcodeSystemProfile3180:
		return zcodeSystem3180JSON
	case config.ZcodeSystemProfile3171:
		return zcodeSystem3171JSON
	}
	return zcodeSystemJSON
}

// zcodeProfileData 解析并缓存「当前伪装版本对应的文案档案」。
//
// 缓存必须按档案键控：probe 子命令与测试会临时改 config.ZcodeClientVersion，
// 换了档案还复用旧文案，就会重演 3.17.1 事故（版本与文案各说各话）。
func zcodeProfileData() ([]any, zcodeDynamicSections) {
	blocks, dynamic, _ := zcodeProfileDataAll()
	return blocks, dynamic
}

// zcodeProfileDataAll 同 zcodeProfileData，并返回当前档案的桌面上下文原文。
// 三个返回值必须在同一把锁内取，避免请求构造期间切档案时拿到混合内容。
func zcodeProfileDataAll() ([]any, zcodeDynamicSections, string) {
	profile := config.ZcodeSystemProfileKey()
	zcodeMu.Lock()
	defer zcodeMu.Unlock()
	if zcodeCacheValid && zcodeCacheProfile == profile {
		return zcodeStaticBlocks, zcodeDynamic, zcodeDesktopContextText
	}
	var parsed zcodeSystemFile
	if err := json.Unmarshal(zcodeProfileSource(profile), &parsed); err != nil || len(parsed.Blocks) == 0 {
		parsed = zcodeSystemFile{Blocks: []any{}}
	}
	zcodeStaticBlocks, zcodeDynamic = parsed.Blocks, parsed.DynamicSections
	zcodeDesktopContextText = parsed.DesktopContext
	zcodeCacheProfile, zcodeCacheValid = profile, true
	return zcodeStaticBlocks, zcodeDynamic, zcodeDesktopContextText
}

// zcodeDesktopContext 当前档案附带的桌面上下文原文；旧档案为空。
func zcodeDesktopContext() string {
	_, _, desktop := zcodeProfileDataAll()
	return desktop
}

// 已知官方模板块文本（所有内嵌档案的 block0/1/2 全集）。
//
// 用途：调用者可能带着旧版本官方 system 进入回退重建（例如本地还是 3.17.x 客户端）。
// 这些块是“被替换掉的官方身份”，不能当作第三方指令并入新 block2；否则旧身份段
// 会整段漂进新提示词。只在 caller 首两块确实是官方前缀+身份时剥离，避免误删
// 调用者自己追加的同名文本块。
var (
	officialTemplatesOnce      sync.Once
	officialPrefixTexts        map[string]bool
	officialIdentityTexts      map[string]bool
	officialBlockTexts         map[string]bool
	officialStaticDynamicTexts map[string]bool
	officialDynamicSections    []zcodeDynamicSections
)

// knownOfficialTemplates 解析所有内嵌档案，返回 prefix / identity / 全部块文本集合。
// 数据是编译期常量，只解析一次；不要按当前档案选择，否则旧模板无法识别。
func knownOfficialTemplates() (prefixes, identities, blocks map[string]bool) {
	officialTemplatesOnce.Do(func() {
		prefixes = map[string]bool{}
		identities = map[string]bool{}
		blocks = map[string]bool{}
		officialStaticDynamicTexts = map[string]bool{}
		for _, source := range [][]byte{zcodeSystemJSON, zcodeSystem3171JSON, zcodeSystem3180JSON, zcodeSystem3191JSON} {
			var parsed zcodeSystemFile
			if err := json.Unmarshal(source, &parsed); err != nil {
				continue
			}
			for index, raw := range parsed.Blocks {
				text, ok := systemBlockText(raw)
				if !ok {
					continue
				}
				blocks[text] = true
				switch index {
				case 0:
					prefixes[text] = true
				case 1:
					identities[text] = true
				case 2:
					// 静态第三块可能带块内自定义后缀，需按完整底座另行识别。
					officialStaticDynamicTexts[text] = true
				}
			}
			if parsed.DynamicSections.BeforeEnvironment != "" && parsed.DynamicSections.AfterEnvironment != "" {
				duplicate := false
				for _, existing := range officialDynamicSections {
					if existing == parsed.DynamicSections {
						duplicate = true
						break
					}
				}
				if !duplicate {
					officialDynamicSections = append(officialDynamicSections, parsed.DynamicSections)
				}
			}
		}
		officialPrefixTexts, officialIdentityTexts, officialBlockTexts = prefixes, identities, blocks
	})
	return officialPrefixTexts, officialIdentityTexts, officialBlockTexts
}

// knownOfficialDynamicSections 旧档案（legacy/3171）的 dynamic 段模板；
// 必须在 knownOfficialTemplates 之后读取，保证 Once 已填充。
func knownOfficialDynamicSections() []zcodeDynamicSections {
	knownOfficialTemplates()
	return officialDynamicSections
}

// systemBlockText 取 system 文本块的 text；非文本块返回 false。
func systemBlockText(raw any) (string, bool) {
	block, ok := raw.(map[string]any)
	if !ok || block["type"] != "text" {
		return "", false
	}
	text, ok := block["text"].(string)
	return text, ok
}

// zcodeDynamicConfig 返回当前档案的 dynamic 段模板（# Environment 前后两段）。
func zcodeDynamicConfig() zcodeDynamicSections {
	_, dynamic := zcodeProfileData()
	return dynamic
}

// ZcodeSystemBlocks 返回 ZCode 官方系统提示词的静态块（JSON 解析失败时为空，对齐 Python 版）。
// 用于 JWT 缺省上下文、回退合并与官方前缀判定；调用者自带官方前缀（或显式空值 /
// 消息内 system）时由网关原样保留其内容，其余走合并路径前置标准块。
//
// 只解析一次静态段（CLI Prefix / Agent Identity，内容是固定的）。
// # Environment 段是否追加由 config.UpstreamInjectEnvironment 决定，默认**不注入**：
// 上游只从第 0 字节校验到身份段末尾，该段可有可无（见 config 里开关处的说明）。
// 开关打开时每次重新生成该段——它必须跟随当前伪装档案，缓存会让改配置后 body 不更新。
//
// 两条分支都必须返回**新切片**：调用方会就地 append，共享切片会让一个请求污染后续
// 所有请求（见 TestSystemBlocksReturnFreshSlice）。
func ZcodeSystemBlocks() []any {
	blocks := copyZcodeStaticBlocks()
	// 3.18.0 起 Environment/Desktop Context 改走普通 user 的 system-reminder，
	// 不再拼进 system。旧开关只服务 legacy/3171 档案，避免 3180 被追加成第 4 块。
	if config.UpstreamInjectEnvironment && !config.ZcodeSystemProfileKey().UsesUserReminderEnvironment() {
		return appendEnvironmentBlock(blocks)
	}
	return blocks
}

// copyZcodeStaticBlocks 复制静态块并落实 3.15.1 起的缓存布局：
// 块 0（CLI Prefix）不带 cache_control，块 1（稳定身份段）保留 ephemeral。
// 所有档案一致，不再只对 electron 删除。
func copyZcodeStaticBlocks() []any {
	staticBlocks, _ := zcodeProfileData()
	blocks := make([]any, 0, len(staticBlocks))
	for i, raw := range staticBlocks {
		block, ok := raw.(map[string]any)
		if !ok {
			blocks = append(blocks, raw)
			continue
		}
		block = maps.Clone(block)
		if cache, ok := block["cache_control"].(map[string]any); ok {
			block["cache_control"] = maps.Clone(cache)
		}
		if i == 0 {
			delete(block, "cache_control")
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// dropHeaders 透传客户端 header 时需要剔除的字段（对齐 agent.py _DROP_HEADERS）。
var dropHeaders = map[string]bool{
	"host":                           true,
	"content-length":                 true,
	"x-api-key":                      true,
	"authorization":                  true,
	"user-agent":                     true,
	"http-referer":                   true,
	"accept-encoding":                true,
	"connection":                     true,
	"cookie":                         true,
	"x-aliyun-captcha-verify-param":  true,
	"x-aliyun-captcha-verify-region": true,

	// 设备指纹头：模型请求**不发**这个头（官方实测如此，设备身份在 body 的
	// metadata.user_id 里，见 metadata.go）。这里必须一并拦掉下游送来的同名头——
	// 我们不再写固定值，放行等于让下游指定本账号的设备指纹，账号隔离形同虚设。
	"x-device-mid": true,

	// 客户端签名头（ClientRequestSigningV4）。签名与 apiKey / session 绑定，
	// 下游客户端的签名对**本账号**无效，透传只会换来 401 VERIFY_SIGNATURE_INVALID；
	// 本网关不实现签名（见 docs/plan-client-format-parity.md §1.5），故一律剔除。
	"x-client-sig":           true,
	"x-client-ts":            true,
	"x-client-version":       true,
	"x-client-nonce":         true,
	"x-client-pow":           true,
	"x-client-sign-verified": true,
	"x-app-id":               true,

	// 中继诊断只在下游响应/本地日志中使用，不把内部关联发给模型上游。
	"x-oneapi-request-id":   true,
	"x-upstream-request-id": true,
	"x-new-api-request-id":  true,
}

// Attribution 一次请求内共享的归因标识，对应官方的
// createModelRequestAttributionHeaders（每个模型请求必带）：
//
//	x-request-id          每请求 UUID
//	x-session-id          会话 id（官方会去掉 sess_ / subagent_agent_ 前缀）
//	x-zcode-trace-id      trace id
//	x-zcode-session-type  main | subagent | other
//	x-query-id            轮次 id（官方会去掉 query_ 前缀）；**总是发送**
//
// ⚠️ 必须**按请求计算一次**，在请求头与 body 之间共享：官方请求里
// metadata.user_id.session_id 与 X-Session-Id 头**恒等**（golden 实测），两处各算
// 一次必然分叉成两个 UUID，而「头里一个会话、body 里另一个会话」是官方从不出现的
// 自相矛盾形态。调用方见 upstream.InjectDeviceMetadata / gateway.RunMessages。
type Attribution struct {
	RequestID   string // x-request-id
	SessionID   string // x-session-id；body 的 metadata.user_id.session_id 同值
	TraceID     string // x-zcode-trace-id
	SessionType string // x-zcode-session-type：main | subagent | other
	QueryID     string // x-query-id（轮次 id）
	QuerySource string // 可选用途；缺失时不能把未知请求伪造成 main_turn。
}

var querySourcePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// NewAttribution 计算一次请求的归因标识。
//
// bodySessionID 是下游在 body 的 metadata.user_id 里声明的会话 id（可为空），
// 只作 X-Session-Id 头缺失时的兜底来源——否则会出现上面说的头体不一致。
//
// 取值优先沿用下游送来的同名头——同一会话的 trace/session 才连续；缺失才合成。
// 目的是**保证这几项永远存在**：官方请求里不会缺它们。
//
// ⚠️ 本函数直接读 incoming，**不依赖透传过滤的结果**。官方客户端必带的
// x-zcode-session-type / x-zcode-trace-id 正是靠这里取回并作为固定头重新写出的；
// 透传循环里对 x-zcode-* 的一刀切丢弃因此不会伤到它们（写测试时别把两件事混起来：
// 改那处过滤不会让本函数的行为变化）。
func NewAttribution(incoming map[string]string, bodySessionID string) Attribution {
	incoming = ValidatedAttributionHeaders(incoming)
	pick := func(name string) string {
		return incoming[name]
	}

	requestID := config.NewUUIDv4()
	sessionID := stripInternalPrefixes(pick("X-Session-Id"), "sess_", "subagent_agent_")
	if sessionID == "" {
		// 合法头优先；正文来源遵守相同预算和别名规则，不能把换行等非法值放进头。
		if validAttributionValue(bodySessionID) {
			sessionID = stripInternalPrefixes(strings.TrimSpace(bodySessionID), "sess_", "subagent_agent_")
		}
	}
	if sessionID == "" {
		sessionID = requestID
	}
	traceID := pick("X-Zcode-Trace-Id")
	if traceID == "" {
		traceID = config.NewUUIDv4()
	}
	sessionType := pick("X-Zcode-Session-Type")
	if sessionType == "" {
		sessionType = "main"
	}
	// x-query-id：**总是**发送。官方每个"轮次"都会生成一个（内部带 query_ 前缀，
	// 输出时剥掉），实测抓包确认它恒在（docs/analysis-client-golden-diff-20260924.md）；
	// 早先只在客户端送来时才发，形态上就是"缺一个官方必带的头"。
	queryID := stripInternalPrefixes(pick("X-Query-Id"), "query_")
	if queryID == "" {
		queryID = config.NewUUIDv4()
	}
	querySource := pick("X-Zcode-Query-Source")
	if !querySourcePattern.MatchString(querySource) {
		querySource = ""
	}
	return Attribution{
		RequestID:   requestID,
		SessionID:   sessionID,
		TraceID:     traceID,
		SessionType: sessionType,
		QueryID:     queryID,
		QuerySource: querySource,
	}
}

// Headers 归因标识的出站形态。
func (a Attribution) Headers() map[string]string {
	headers := map[string]string{
		"X-Request-Id":         a.RequestID,
		"X-Session-Id":         a.SessionID,
		"X-Zcode-Trace-Id":     a.TraceID,
		"X-Zcode-Session-Type": a.SessionType,
		"X-Query-Id":           a.QueryID,
	}
	if querySourcePattern.MatchString(a.QuerySource) {
		headers["X-Zcode-Query-Source"] = a.QuerySource
	}
	return headers
}

// WithFreshRequestID 换一个新请求 id，其余归因标识原样保留。
//
// 官方语义（CLI 日志实证，model.retry.delay.resolved 事件）：同一轮次（queryId 不变）
// 内**每次上游 HTTP 尝试都换新 requestId**——重试 4 次可见 4 个不同的 id；而
// session/trace/query 保持。本网关的换号重试发生在同一轮次里，若整轮共享一个
// request-id，会把不同 HTTP 尝试错误地标成同一个尝试。
// 换号时继续保留逻辑身份是当前透明模式的既有契约；是否为换号重建 session/query/trace
// 需要独立证据和决策，不以官方正常同号重试样本替代这项判断。
//
// body 不含 request-id（metadata 只有 device_id/account_uuid/session_id），因此
// 刷新它不影响 body 与内容视图指纹。
func (a Attribution) WithFreshRequestID() Attribution {
	a.RequestID = config.NewUUIDv4()
	return a
}

// stripInternalPrefixes 去掉官方客户端在输出归因头时会剥掉的内部前缀。
//
// 官方对 x-session-id 剥 sess_ / subagent_agent_（normalizeModelSessionIdForAttribution）、
// 对 x-query-id 剥 query_（modelQueryHeaderValue），所以官方请求里这几项**从来不含**
// 前缀。下游若送来带前缀的形态，原样转发就与官方形态不同。
//
// 语义刻意与官方一致：逐个前缀累进剥离；若剥离后为空则退回原值（官方 `n || e`）。
func stripInternalPrefixes(v string, prefixes ...string) string {
	out := v
	for _, p := range prefixes {
		if strings.HasPrefix(out, p) && len(out) > len(p) {
			out = out[len(p):]
		}
	}
	if out == "" {
		return v
	}
	return out
}

// Request 构造结果：目标 URL 与请求头。
type Request struct {
	URL     string
	Headers map[string]string
}

// BuildRequest 对应 Python 版 build_request：
// JWT 账号走 zcode.z.ai 主端点，API Key 账号走 api.z.ai 回退端点；两种模式出站
// 鉴权形态相同：`Authorization: Bearer <凭据>` + `X-Api-Key: <同一凭据>` 双头同值
// （官方把凭据作为 AI SDK apiKey 注入 x-api-key，client 层再补 Authorization）。
// verifyParam/verifyRegion 为验证码令牌（仅 JWT 账号）；incomingHeaders 为客户端透传头。
//
// 归因标识由本函数内部现算（不接收 body 的会话），只适合不关心 body 的调用方与测试；
// 网关请用 BuildRequestWithAttribution，把**按请求算一次**的标识同时喂给头与 body。
func BuildRequest(acc *model.Account, verifyParam, verifyRegion string, incomingHeaders map[string]string) (Request, error) {
	return BuildRequestWithAttribution(acc, verifyParam, verifyRegion, incomingHeaders,
		NewAttribution(incomingHeaders, ""))
}

// BuildRequestWithAttribution 用调用方算好的归因标识构造请求（其余同 BuildRequest）。
//
// 头合并的优先级是固定的：**网关固定头恒胜**。客户端透传头先落，固定头最后覆写，
// 因此客户端不能改掉鉴权、网关标识，也不能把设备指纹塞进请求头（x-device-mid 直接
// 被丢弃，设备身份只走 body 的 metadata.user_id）。
//
// 出站头分三组（对齐官方 3.14.3，见 docs/plan-client-format-parity.md §1.2/§1.4）：
//
//  1. 来源头：User-Agent / X-Title / X-Release-Channel / X-Client-Language /
//     X-Client-Timezone / X-Platform / X-Os-Category / X-Os-Version /
//     X-ZCode-App-Version / X-ZCode-Agent / HTTP-Referer —— 全部由伪装档案派生；
//  2. 归因头：x-request-id / x-zcode-session-type / x-zcode-trace-id /
//     x-session-id / x-query-id —— 优先沿用下游的值，缺失则合成；
//  3. 鉴权与传输头。
func BuildRequestWithAttribution(acc *model.Account, verifyParam, verifyRegion string, incomingHeaders map[string]string, attr Attribution) (Request, error) {
	if err := ValidateAccountContextHeaders(incomingHeaders); err != nil {
		return Request{}, err
	}
	var targetURL, authValue, apiKeyValue string
	if acc.Provider == model.ProviderZai {
		if acc.Mode == "jwt" && acc.JWTToken != nil {
			targetURL = config.UpstreamZai
			authValue = "Bearer " + *acc.JWTToken
			apiKeyValue = *acc.JWTToken
		} else if acc.APIKey != nil {
			targetURL = config.UpstreamZaiFallback
			authValue = "Bearer " + *acc.APIKey
			apiKeyValue = *acc.APIKey
		} else {
			return Request{}, errors.New("账号缺少有效凭证")
		}
	} else {
		return Request{}, fmt.Errorf("未知提供商: %s", acc.Provider)
	}

	// 伪装档案：平台 / 语言 / 时区 / 标题全部由它派生，与 body 里 # Environment 段
	// **同源**（见 config/profile.go）。这不是风格问题：官方客户端这两处本来就
	// 派生自同一个三元组，任何一处各写一份都会长出头体互相矛盾。
	prof := config.ZcodeClientProfile()

	// 网关固定头：客户端透传头一律不得改写这些取值。
	fixed := map[string]string{
		"Content-Type": "application/json",
		// ⭐ 鉴权双头同值（GAP-15）：官方把凭据作为 AI SDK 的 apiKey 传入
		// （fan({apiKey}) 注入 x-api-key），client 层 dRs() 再补一条
		// Authorization: Bearer —— 两个头恒为同一个值。只发其一与官方形态
		// 不同（golden 抓包与 zcode.cjs 静态还原双证）。
		"Authorization":     authValue,
		"X-Api-Key":         apiKeyValue,
		"Anthropic-Version": "2023-06-01",
		// undici（Node fetch）的传输层默认头：官方经 undici 出站，这三项恒在
		//（golden 实测 accept: */*、accept-language: *、sec-fetch-mode: cors）。
		// 缺它们与缺身份头一样可被指纹化。
		"Accept":          "*/*",
		"Accept-Language": "*",
		"Sec-Fetch-Mode":  "cors",
		// 模型请求的 UA 是 ai-sdk 拼的，带 provider-utils 与 runtime 后缀；
		// 裸 `ZCode/<版本>` 是非模型接口（配置/额度/领取）用的，两者不可混用。
		"User-Agent":          prof.ModelUserAgent(),
		"X-ZCode-App-Version": config.ZcodeClientVersion,
		"X-ZCode-Agent":       "glm",
		// 官方写的是 origin，**不带尾斜杠**。
		"HTTP-Referer": config.ZcodeEndpointOrigin,
		// 官方来源头（buildCliZCodeSourceHeaders）的其余部分。缺这些头与多发头
		// 一样是差异——官方模型请求恒带这 11 项。
		"X-Title":           prof.Title(),
		"X-Release-Channel": prof.ReleaseChannel,
		"X-Client-Language": prof.Language,
		"X-Client-Timezone": prof.Timezone,
		"X-Platform":        prof.Platform(),
		"X-Os-Category":     prof.OSCategory(),
		"X-Os-Version":      prof.OSRelease,
	}
	// X-Device-Mid 在**官方模型请求里并不存在**（只有非模型接口带，golden 实测）。
	// 设备指纹改由 body 的 metadata.user_id.device_id 承载（upstream.InjectDeviceMetadata），
	// 每账号一份 ⇒ 账号隔离不依赖本头。开关默认 false，只为应急回滚保留。
	if config.UpstreamSendDeviceMid {
		fixed["X-Device-Mid"] = acc.DeviceMidOr(config.DeviceMid())
	}
	// 归因头与固定头同级：客户端不能改写它们（取值已优先沿用客户端送来的值）。
	for key, value := range attr.Headers() {
		fixed[key] = value
	}
	if verifyParam != "" {
		fixed["X-Aliyun-Captcha-Verify-Param"] = verifyParam
		if verifyRegion != "" {
			fixed["X-Aliyun-Captcha-Verify-Region"] = verifyRegion
		}
	}

	// 透传头先合并，并把键统一为规范形式。不规范化的话，固定头与客户端送来的同名
	// 小写头会在 map 里各占一个键；下游 `Header.Set` 又把两者归一到同一名字，
	// 最终取值便取决于 map 的迭代顺序——同名头的结果成了随机的，这正是客户端能
	// 间接影响固定头的成因。
	//
	// x-zcode-* 一律不透传：X-ZCode-Agent / X-ZCode-App-Version 由固定头覆盖，
	// 而 x-zcode-session-type / x-zcode-trace-id 由 NewAttribution 从原始
	// incomingHeaders 里取回并作为固定头写出（见该函数说明），无需在这里放行；
	// 其余未知的 x-zcode-*（如 x-zcode-rpc-client-mode）属于下游自身上下文，
	// 转发出去会让本次请求带上不属于它的语义。
	headers := make(map[string]string, len(fixed)+len(incomingHeaders))
	for key, value := range incomingHeaders {
		lower := strings.ToLower(key)
		if dropHeaders[lower] || strings.HasPrefix(lower, "x-zcode") {
			continue
		}
		headers[textproto.CanonicalMIMEHeaderKey(key)] = value
	}
	// 固定头最后写回，同名透传头被覆盖——固定头必胜。
	for key, value := range fixed {
		headers[key] = value
	}

	return Request{URL: targetURL, Headers: headers}, nil
}
