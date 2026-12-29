// 网关引擎：/v1/messages 的选号 + 验证码 + 上游调用 + 错误分类循环。
// 对应 Python 版 routes/gateway.py 的 messages() 与 _try_account()。
// M4 的 OpenAI 兼容层复用本引擎（通过 DeliverFunc 自定义交付）。
package gateway

import (
	"bytes"
	"context"
	cryptoRand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"time"

	"zcode2api/internal/captcha"
	"zcode2api/internal/config"
	"zcode2api/internal/model"
	"zcode2api/internal/proxy"
	"zcode2api/internal/requeststats"
	"zcode2api/internal/store"
	"zcode2api/internal/upstream"
	"zcode2api/internal/web"
)

// Delivery 上游 200 响应的交付物；Body 已被 usage 收集器包装（流式）或已缓冲。
type Delivery struct {
	StatusCode  int
	ContentType string
	Header      http.Header
	Body        io.Reader
}

// DeliverFunc 交付上游 200 响应；返回 nil 表示客户端完整接收（计入 usage 统计），
// 返回错误表示客户端侧中断（不累计 usage，语义对齐 Python 版）。
type DeliverFunc func(d Delivery) error

// Engine 选号 + 验证码 + 上游调用 + 错误分类循环。
type Engine struct {
	Store                  *store.Store
	Captcha                *captcha.Manager
	Client                 *http.Client
	defaultDirectClient    *http.Client
	defaultDirectTransport *http.Transport

	// BusyRetryDelays 3010 并发准入的重试延迟（默认 1s/2s；测试可缩短）。
	BusyRetryDelays []time.Duration
	// RateLimitRetryDelay 瞬时限流原地重试的等待时长（默认 1s；测试可置 0）。
	// 与 BusyRetryDelays 分开配置，两者语义不同：3010 是模型级准入、换号无用，
	// 瞬时限流只值一次对冲。
	RateLimitRetryDelay time.Duration
	// OverloadRetryDelays 平台过载（529 / 业务码 1305）的原地退避档位，默认 1s/3s。
	// 同样与 BusyRetryDelays 分开：过载是平台侧拥塞，与账号无关，既不改账号状态
	// 也不换号，只按自己的档位退避重试。
	OverloadRetryDelays []time.Duration
	// OnQuotaRefresh 成功/耗尽后触发的额度刷新（M3 接入 quota 包；nil 跳过）。
	OnQuotaRefresh func(acc *model.Account)

	// replay 重放防护表（P1-3）：跨请求共享，按「内容指纹+模型」记住最近一次请求级
	// 风控判定，TTL 内同内容请求直接快速失败 —— 阻止上游账号标记随重放扩散。
	// nil = 禁用（ReplayGuardTTL <= 0）。跨请求共享正是它的意义：上一个请求刚把
	// 两个账号喂给特征 body，下一个相同 body 的请求必须立即被挡住。
	replay *ReplayGuard
	// truncateRetry 重试感知选线：按「内容指纹+模型」记住最近断流过的线路，TTL 内的
	// 同内容重试请求整线避让。nil = 禁用（TruncateRetryAvoidTTL <= 0）。见 truncateguard.go。
	truncateRetry *TruncateRetryGuard

	now func() time.Time
}

// NewEngine 创建引擎；client 为 nil 时使用默认上游客户端。
func NewEngine(st *store.Store, cm *captcha.Manager, client *http.Client) *Engine {
	var defaultDirect *http.Client
	if client == nil {
		client = defaultUpstreamClient()
		defaultDirect = client
	}
	e := &Engine{
		Store:               st,
		Captcha:             cm,
		Client:              client,
		BusyRetryDelays:     NewBusyRetryDelays(),
		RateLimitRetryDelay: RateLimitRetryDelay,
		OverloadRetryDelays: OverloadRetryDelays,
		now:                 time.Now,
	}
	if defaultDirect != nil {
		e.defaultDirectClient = defaultDirect
		e.defaultDirectTransport = defaultDirect.Transport.(*http.Transport)
	}
	if ReplayGuardTTL > 0 {
		e.replay = NewReplayGuard(time.Duration(ReplayGuardTTL)*time.Second, e.now)
	}
	e.truncateRetry = NewTruncateRetryGuard(config.TruncateRetryAvoidTTL, e.now)
	return e
}

// SetNow 注入时钟（测试用）。
func (e *Engine) SetNow(fn func() time.Time) { e.now = fn }

// clientFor 返回账号出站客户端：配置了代理（proxy_url，含代理线路指派）时
// 走代理 Transport，否则用引擎默认客户端。构造失败仍须由派发准入拒绝，不能静默换路。
func (e *Engine) clientFor(acc *model.Account) (*http.Client, store.ProxyEgress) {
	egress := e.Store.ProxyEgress(acc)
	if acc == nil || acc.ProxyURL == nil || *acc.ProxyURL == "" {
		// 注入客户端可以自行选出口；不能把它的成功响应冒称为已经确认的直连对照。
		var transport *http.Transport
		if e.Client != nil {
			transport, _ = e.Client.Transport.(*http.Transport)
		}
		if e.Client != e.defaultDirectClient || transport == nil || transport != e.defaultDirectTransport || transport.Proxy != nil {
			egress.Mode, egress.Label, egress.Endpoint, egress.Reason = "custom_client", "custom_client", "custom", "injected_client"
		}
		return e.Client, egress
	}
	t, err := proxy.TransportFor(*acc.ProxyURL)
	if err != nil {
		return e.Client, e.Store.DirectEgress(acc, "direct_fallback")
	}
	return &http.Client{Transport: t}, egress
}

// defaultUpstreamClient 对齐 Python 版超时语义：连接 30s、响应头最长 120s、
// 响应体流式读取不设超时（长连接 SSE）。
func defaultUpstreamClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 120 * time.Second,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

// runResult 循环结束状态：Delivered=true 表示已通过 deliver 交付上游 200
// （handler 不得再写响应）；否则 Status/Body 是要回给客户端的错误 JSON。
type runResult struct {
	Delivered bool
	Status    int
	Body      any
	// AbortConnection 表示交付已开始、但按 abort 策略需要直接断开连接
	// （不让 chunked 正常收尾）。HTTP 层据此 panic(http.ErrAbortHandler)。
	AbortConnection bool
	RetryAfter      time.Duration
}

// attemptResult 单次账号尝试的出路：retrySame（同账号再试一次）、
// switchAccount（换下一个账号）、final（终止并返回）。
type attemptResult struct {
	retrySame      bool
	switchAccount  bool
	final          runResult
	quotaRecovered bool   // 完整成功交付，供独占 API Key 恢复探测确认使用。
	avoid          string // 本次失败的线路 identity；换号时加入请求级回避集合。
	timeoutRetry   bool   // 本次失败消耗了一次 408/524 换线预算（计数在请求级）。
	uplinkSlow     bool   // 本次失败被上行速率闸门判定「传不完」（线路带宽问题）。
	// streamEarlyTruncate 表示上游在「产出任何内容之前」就断了，客户端一个字节都
	// 没收到：这次尝试对客户端不可见，可以换号重打（见 truncate.go 的预缓冲说明）。
	streamEarlyTruncate bool
}

// attemptBudget 单账号内的三类重试预算，各自独立计数。
// 此前三者共用同一个循环变量 captchaAttempt：一次验证码重试就会吃掉 3010 的
// 等待预算，且 BusyRetryDelays 会按验证码次数取到错误下标——语义完全不同的两件事
// 共用一个数，扩展时会咬人。
type attemptBudget struct {
	captcha  int // 验证码刷新（含首次尝试，上限 MaxCaptchaRetries）
	busy     int // 3010 并发准入等待（上限 len(BusyRetryDelays)）
	rate     int // 瞬时限流原地重试（上限 MaxRateLimitRetries）
	overload int // 平台过载退避重试（上限 len(OverloadRetryDelays)）
	// timeout 是**请求级**计数（跨账号共享）：每换一次号就 +1，
	// 由 RunMessages 回填，避免每个账号都各拿一份预算。
	timeout int
}

// RunMessages 执行完整循环。body 是入口 NormalizeBody 后的请求体；
// incomingHeaders 为客户端透传头；deliver 在上游 200 时被调用一次。
func (e *Engine) RunMessages(ctx context.Context, body map[string]any, incomingHeaders map[string]string, deliver DeliverFunc) runResult {
	// 调用方的卡/订阅上下文不能与池中账号混搭；必须在选号和验证码之前拒绝。
	if err := upstream.ValidateAccountContextHeaders(incomingHeaders); err != nil {
		return errResult(http.StatusBadRequest, "unsupported_account_context", err.Error())
	}
	modelName, _ := body["model"].(string)
	stream := bodyBool(body, "stream")
	reqID := RequestShortID(ctx)
	// 观测诊断行：每请求恰好一条，收尾期输出（defer 保证早退路径也发）。
	// 刻意不改 web.Req/ReqOk/ReqErr 的形态，也不改本函数的导出签名
	//（reqID 本就在函数内生成，三个外部调用点无需改动）。
	diag := NewReqDiag(reqID, orDash(modelName), stream, body, e.now)
	diag.SetTrace(ctx)
	if diag.GatewayRequestID == "" {
		// 直接调用引擎也冻结一次入口身份，换号/重试不能冒充独立内容输入。
		diag.GatewayRequestID = config.NewUUIDv4()
	}
	// 请求级墙钟预算（0=关闭）：只回答「还能不能再发起一次尝试」，**不派生 ctx**。
	// 已经开始的流式交付必须能跑完——掐断长回答比慢更糟。判定点有两处：
	//   - 每轮选号之前（本循环）；
	//   - tryAccount 内每次出站之前（捕获验证码等待等耗时）。
	var deadlineAt time.Time
	if config.RequestDeadline > 0 {
		deadlineAt = e.now().Add(config.RequestDeadline)
	}
	// 重放防护（P1-3）：同一份内容刚刚被判定请求级风控 ⇒ TTL 内直接快速失败。
	// 上游 405 是两段式（内容触发 + 账号标记），请求级判定成立时每个被尝试的账号都
	// 已被服务端标记；窗口期内继续接同内容请求只会把下一个健康账号再标记一个
	//（09-24 凌晨 14 次重放冷却 67 号、整池清空的直接机制）。见 replayguard.go。
	contentKey := ContentKey(orDash(modelName), body)
	diag.SetContentKey(contentKey)
	// 风控判定范围：**必须按请求创建**（Engine 跨请求共享，挂上去会让并发请求互相误判）。
	// 用于把「账号级风控」（换号即成功）与「请求级风控」（同一 body 换谁都被拒）分开。
	// 请求级处置：停止换号、保留本地阶梯冷却、登记重放防护。见 riskscope.go。
	//
	// 刻意与 diag 一起声明在 defer 之前：诊断行要排印本请求的风控范围，而 defer 里的
	// 闭包只能引用它之前已声明的变量。
	scope := NewRiskScope(contentKey)
	defer func() {
		// 总耗时在这里统一冻结（而不是在 finishDelivery 里）：早退路径
		//（如 no_available_account）从来没走到交付，也应当有可读的耗时。
		diag.Finish(diag.Now())
		// 风控范围取收尾期的最终值：本请求命中的**不同**账号数，≥2 即请求级。
		// 放在这里而不是每条失败分支里，早退路径（选不出号、配置错误）也能带上。
		diag.SetRiskAccounts(scope.Accounts())
		web.Diag(diag.ReqID, diag.Format())
	}()
	// 先安装收尾再判断重放；零出站的调用也必须可关联、可计时。
	// Take 会消耗一次性放行余额（判定后允许同内容再试一次），Remaining 不会。
	if blocked, remaining := e.replay.Take(contentKey); blocked {
		diag.ReplayBlocked, diag.ReplayWait = true, remaining
		diag.ErrText = "risk_control_cooldown"
		web.ReqErr(reqID, "重放防护命中：相同内容刚被判定请求级风控，窗口内不再消耗账号")
		return withRetryAdvice(errResult(http.StatusServiceUnavailable, "risk_control_cooldown",
			"相同请求内容刚刚被上游风控拦截，请稍后重试或修改请求内容"), remaining)
	}
	web.Req(reqID, orDash(modelName), stream)

	// 归因标识**按请求算一次**：出站头与 body 的 metadata.user_id.session_id 必须
	// 共享同一个会话 id（官方恒等），两处各算一次必然分叉。换号重试沿用同一份，
	// 因为它仍是同一个入站请求。见 upstream.NewAttribution。
	attr := upstream.NewAttribution(incomingHeaders, upstream.MetadataSessionID(body))
	// 会话引用只落哈希：诊断行按它分组比较「同会话连续请求是否换了账号」（粘性实验的
	// 唯一取数口径），原值不入日志。
	diag.Session = SessionRef(attr.SessionID)

	tried := map[string]bool{}
	// 请求级线路回避：被首字节预算或 408/524 判过超时的线路，本请求不再选绑定在它
	// 上面的账号。"换号"因此变成"换线"——否则 24 个账号共享一条慢线时，换谁都是再
	// 等一个同样的预算。
	avoid := map[string]bool{}
	// 重试感知：同一份内容刚刚在哪些线路上被掐断，本次整线避让（见 truncateguard.go）。
	// 客户端重试原样重放请求体，因此内容指纹天然命中；一条线常挂多个账号，只靠账号级
	// 回避挡不住「换了账号还是同一条线」。
	if lines := e.truncateRetry.Avoid(contentKey, e.now()); len(lines) > 0 {
		for _, line := range lines {
			avoid[line] = true
		}
		web.Warn(reqID, fmt.Sprintf("同内容重试：避让最近断流的 %d 条线路", len(lines)))
	}
	// 408/524 换线预算按请求计数（跨账号共享）：否则每个账号都会各拿一份预算，
	// 两个账号就会各重试一次，预算形同虚设。
	timeoutRetries := 0
	// 上行速率闸门淘汰次数：用于终态判定——全部尝试都因「传不完」被淘汰时，
	// 如实返回「线路带宽不足」，而不是伪装成 524 或 no_available_account。
	uplinkSlow := 0
	// 未交付断流次数：上游在「产出内容之前」就断了，客户端一个字节都没收到。
	// 这类尝试对客户端不可见，正常情况下会被换号重打掩盖掉；只有全部尝试都这样
	// 才需要给客户端一个 5xx（客户端按 statusCode>=500 判定可重试）。
	earlyTruncate := 0
	probeTried := false
	for range MaxAccountAttempts {
		if !deadlineAt.IsZero() && !e.now().Before(deadlineAt) {
			// 预算已在上一轮尝试里用尽：不再选号，也不惩罚任何账号。
			diag.DeadlineHit = true
			web.ReqErr(reqID, fmt.Sprintf("请求总耗时超过 %s，已停止换号（已尝试 %d 个账号）",
				config.RequestDeadline, diag.Attempts))
			return requestDeadlineResult(diag.Attempts)
		}
		acc := e.Store.SelectAvoiding(model.ProviderZai, tried, modelName, avoid)
		var probe *store.QuotaProbe
		if acc == nil && !probeTried && ctx.Err() == nil {
			var err error
			probe, err = e.Store.AcquireQuotaProbe(model.ProviderZai, tried, modelName, e.now())
			if err != nil {
				web.Warn(reqID, "保存模型恢复探测状态失败: "+err.Error())
			}
			if probe != nil {
				probeTried, acc = true, probe.Account
				web.Warn(reqID, fmt.Sprintf("账号 %s 的 %s 等待期已过，独占探测额度恢复", acc.Name, modelName))
			}
		}
		if acc == nil {
			break
		}
		tried[acc.ID] = true
		diag.Attempts++
		res := func() (result attemptResult) {
			if probe != nil {
				defer func() {
					_, err := e.Store.FinishQuotaProbe(probe, result.quotaRecovered && ctx.Err() == nil, e.now())
					if err != nil {
						web.Warn(reqID, "保存模型恢复结果失败: "+err.Error())
					}
				}()
			}
			return e.tryAccount(ctx, reqID, acc, body, modelName, stream, incomingHeaders, attr, deliver, diag, scope, timeoutRetries, deadlineAt)
		}()
		if res.retrySame {
			continue
		}
		if res.timeoutRetry {
			timeoutRetries++
		}
		if res.uplinkSlow {
			uplinkSlow++
		}
		if res.streamEarlyTruncate {
			earlyTruncate++
		}
		if res.switchAccount {
			if res.avoid != "" {
				avoid[res.avoid] = true
			}
			continue
		}
		return res.final
	}

	// 全部尝试都因上行不达标被淘汰：如实说「线路传不动」，并给 30 秒后重试的建议。
	// 不能落到 no_available_account —— 账号是好的，问题在出口带宽。
	if uplinkSlow > 0 {
		web.ReqErr(reqID, fmt.Sprintf("所有候选线路上行带宽不足（已淘汰 %d 条），请求体 %s",
			uplinkSlow, dashBytes(diag.BodyBytes)))
		return withRetryAdvice(errResult(http.StatusServiceUnavailable, "upstream_uplink_too_slow",
			"当前可用代理线路的上行带宽不足以传完本次请求，请稍后重试或减小上下文"), 30*time.Second)
	}

	// 全部尝试都在「产出内容之前」被上游掐断：客户端还没收到任何字节，可以安全地
	// 用一个 5xx 结束（客户端按 statusCode>=500 判定可重试），而不是 200 + 错误帧。
	if earlyTruncate > 0 {
		web.ReqErr(reqID, fmt.Sprintf("上游在产出内容前中断（已换号重试 %d 次，客户端未收到任何字节）", earlyTruncate))
		return errResult(http.StatusBadGateway, "upstream_stream_interrupted",
			"上游在产出内容前中断，请重试")
	}

	// 选不出号 ≠ 「账号没绑定模型/额度用完」：冷却、风控、停用、整号耗尽都会走到
	// 这里。错误体如实携带池状态分解（文案 + 结构化 details），别再让一次整池
	// 冷却被静态文案误读成绑定问题（2026-09-20 事故）。
	stat := e.Store.PoolStats(model.ProviderZai, modelName)
	// 模型维度的确定性不可用：每个非归档账号对该模型的权益都已确定，且都是「不含」
	// ——官方下架或配额到期后就是这种形态。这不是「暂时没号」，不能回 503：客户端
	// 与中转层会把 5xx 当临时故障反复重试，把一次必然失败的请求放大成整池压力。
	// 改用 400 + 可程序化判读的 type，并给出手上确有权益的替代模型。
	// 只要还有一个账号持有它（哪怕正在冷却/耗尽/停用）、或权益未知（没刷过快照 /
	// 旧快照身份不明），都不判定：那些是「此刻没号」或「还说不准」，仍走下面的 503
	// 分支让客户端可以重试。
	accounts := e.Store.ListAccounts("")
	now := time.Now()
	if DeterministicModelUnavailable(accounts, modelName, now) {
		unavailableAccounts := UnavailableAccountCount(accounts, modelName, now)
		snapshotAccounts := SnapshotAccountCount(accounts)
		suggested := SuggestedModels(accounts, modelName, now)
		web.ReqErr(reqID, fmt.Sprintf("模型 %s 确定性不可用：%d 个账号的套餐均不含此模型（可能已下架、未开通或已到期）",
			modelName, unavailableAccounts))
		return errResultWithDetails(http.StatusBadRequest, "model_not_available",
			DeterministicUnavailableMessage(modelName, unavailableAccounts, suggested),
			DeterministicUnavailableDetails(stat, modelName, unavailableAccounts, snapshotAccounts, suggested))
	}
	detailText := PoolStatusText(stat)
	if modelName != "" {
		if detailText != "" {
			web.ReqErr(reqID, fmt.Sprintf("模型 %s 無可用帳號（%s）", modelName, detailText))
			return errResultWithDetails(http.StatusServiceUnavailable, "no_available_account",
				fmt.Sprintf("模型 %s 目前無可用帳號（%s），請在後台檢查帳號狀態", modelName, detailText),
				PoolStatusDetails(stat, modelName))
		}
		web.ReqErr(reqID, fmt.Sprintf("模型 %s 無可用帳號（未提供此模型或額度已用完）", modelName))
		return errResultWithDetails(http.StatusServiceUnavailable, "no_available_account",
			fmt.Sprintf("模型 %s 目前無可用帳號（帳號未提供此模型或額度已用完），請在後台檢查帳號狀態", modelName),
			PoolStatusDetails(stat, modelName))
	}
	if detailText != "" {
		web.ReqErr(reqID, "无可用账号: "+detailText)
		return errResultWithDetails(http.StatusServiceUnavailable, "no_available_account",
			fmt.Sprintf("所有账号均不可用（%s），请在后台检查账号状态", detailText),
			PoolStatusDetails(stat, modelName))
	}
	web.ReqErr(reqID, "无可用账号 / 额度均已耗尽")
	return errResult(http.StatusServiceUnavailable, "no_available_account",
		"所有账号均不可用或额度已用完，请在后台检查账号状态")
}

// tryAccount 单个账号的尝试：内层为同账号重试（验证码刷新 / 3010 等待 / 瞬时限流）。
// 循环的每一次 continue 都必须先从 attemptBudget 对应类目里扣一次预算，二者手动
// 保持一致——预算之和加首次尝试即循环上界，任何一条路径漏记账都会让循环不收敛。
//
// scope 是本请求的风控判定范围，只读不写账号状态；为 nil 时（防御）退化为逐号冷却的旧行为。
func (e *Engine) tryAccount(
	ctx context.Context,
	reqID string,
	acc *model.Account,
	body map[string]any,
	modelName string,
	stream bool,
	incomingHeaders map[string]string,
	attr upstream.Attribution,
	deliver DeliverFunc,
	diag *ReqDiag,
	scope *RiskScope,
	timeoutRetries int,
	deadlineAt time.Time,
) attemptResult {
	// JWT 决定鉴权、system 和错误分类；是否取验证码由模型专用入口独立判断。
	isJWT := acc.Mode == "jwt"

	// 记录出口身份：账号名与线路标签。账号在 Select 之后才可得，这正是起始行
	// （web.Req）打不出它的原因。多次尝试时以最后一次为准，逐次明细仍在既有
	// [~] 行里（那些行本来就带账号名）。
	if diag != nil {
		diag.AccName = acc.Name
		diag.Route = e.Store.ProxyLabel(acc)
	}

	var b attemptBudget
	b.timeout = timeoutRetries
	budget := 1 + MaxCaptchaRetries + len(e.BusyRetryDelays) + MaxRateLimitRetries + len(e.OverloadRetryDelays)

	for range budget {
		// 验证码求解、3010 等待等都可能吃掉时间：每次真正出站前再判一次总预算。
		// 这里只结束请求，不标记账号——等待太久不是账号的错。
		if !deadlineAt.IsZero() && !e.now().Before(deadlineAt) {
			if diag != nil {
				diag.DeadlineHit = true
			}
			attempts := 0
			if diag != nil {
				attempts = diag.Attempts
			}
			return attemptResult{final: requestDeadlineResult(attempts)}
		}
		// x-request-id 按**上游 HTTP 尝试**换新：官方同一轮次（queryId 不变）内每次
		// attempt 都换新 requestId（CLI 日志实证）。本循环内的验证码重试等多次出站
		// 同样如此；session/trace/query 保持（轮次与会话连续）。
		attr = attr.WithFreshRequestID()
		var verifyParam, verifyRegion string
		if isJWT {
			captchaStarted := time.Now()
			token, err := e.Captcha.GetModelVerifyParam(ctx)
			if err == nil && token != nil && token.TakeStats.Valid {
				diag.SetCaptchaTake(token.TakeStats.Wait, token.TakeStats.PoolSize,
					token.TakeStats.EmptyTake, token.TakeStats.MintFail)
			} else if err != nil {
				stats := captcha.TakeStatsFromError(err)
				wait := stats.Wait
				if !stats.Valid {
					wait = time.Since(captchaStarted)
				}
				diag.SetCaptchaTake(wait, stats.PoolSize, stats.EmptyTake, stats.MintFail)
			}
			if err != nil {
				e.Captcha.Invalidate()
				b.captcha++
				e.recordError(acc, model.ErrorKindCaptchaFailed, "验证码自动求解失败: "+err.Error())
				if b.captcha < MaxCaptchaRetries {
					web.Warn(reqID, fmt.Sprintf("验证码自动求解失败，刷新令牌重试（第 %d 次）", b.captcha))
					continue
				}
				return attemptResult{final: e.captchaRequired(reqID, err.Error())}
			}
			if token != nil {
				verifyParam, verifyRegion = token.VerifyParam, token.Region
			}
		}

		// 每个账号在副本上整形；后续设备注入不得污染原始请求或其它账号的副本。
		actualBody := shallowCopyBody(body)
		NormalizeBody(actualBody, isJWT)
		// 内容视图（= 下游内容 + 网关整形）在注入账号身份**之前**取：设备指纹每账号
		// 一份，算进指纹会让同一份内容在换号后指纹不同，而 diag 的 bodyhash 正是用来
		// 判读「这个 body 打过几个账号」的（见 ReqDiag.SetBody）。
		var contentView []byte
		if diag != nil {
			contentView, _ = marshalJSON(actualBody)
		}
		// 设备身份走 body（官方形态）：模型请求头里**不带** X-Device-Mid，官方把指纹
		// 放在 metadata.user_id.device_id 里。这里取**本账号**的指纹 —— 每账号一份，
		// 账号隔离因此不依赖请求头（见 upstream.InjectDeviceMetadata / config 的开关）。
		upstream.InjectDeviceMetadata(actualBody, acc.DeviceMidOr(config.DeviceMid()), attr.SessionID)
		diag.SetPreparedBody(body, actualBody, isJWT)
		payload, err := marshalJSON(actualBody)
		if err != nil {
			web.Err(reqID, fmt.Sprintf("请求体序列化失败: %v", err))
			return attemptResult{final: errResult(http.StatusBadRequest, "invalid_request", "请求体无法序列化")}
		}
		if diag != nil {
			// 字节数取实际 payload，指纹取内容视图。入口处拿不到这两个真值。
			diag.SetBody(payload, contentView)
		}

		req, err := upstream.BuildRequestWithAttribution(acc, verifyParam, verifyRegion, incomingHeaders, attr)
		if err != nil {
			if errors.Is(err, upstream.ErrUnsupportedAccountContext) {
				return attemptResult{final: errResult(http.StatusBadRequest, "unsupported_account_context", err.Error())}
			}
			e.mark(acc, model.StatusInvalid, model.ErrorKindAuthFailed, err.Error())
			web.Warn(reqID, fmt.Sprintf("账号 %s 凭证无效，切换下一个", acc.Name))
			return attemptResult{switchAccount: true}
		}
		upstream.ApplyMessageCapabilities(&req, actualBody)

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(payload))
		if err != nil {
			// 失败源于 req.URL（即 ZAI_UPSTREAM_URL 配置），与账号凭证无关。
			// 标 invalid 会把整池账号逐个标失效并落库，且 last_error 指向错误方向；
			// 配置错误换号也修不好，直接终止并如实报告。
			web.Err(reqID, fmt.Sprintf("上游地址无效（检查 ZAI_UPSTREAM_URL）: %v", err))
			return attemptResult{final: errResult(http.StatusBadGateway, "invalid_upstream_url",
				"上游地址配置无效，请检查 ZAI_UPSTREAM_URL")}
		}
		for k, v := range req.Headers {
			httpReq.Header.Set(k, v)
		}

		client, egress := e.clientFor(acc)
		client = ModelAttemptClient(client)
		entry := ""
		if diag != nil {
			entry = diag.GatewayRequestID
		}
		attemptCtx, release, permitErr := BeginProxyAttempt(ctx, e.Store, acc, egress, httpReq, actualBody, entry)
		if permitErr != nil {
			// 未取得许可就没有出站，不记账号故障、不以另一条代理掩盖人工配置错误。
			web.Warn(reqID, "选定路由不可用或快照已过期，本次未派发")
			return attemptResult{final: errResult(http.StatusServiceUnavailable, "selected_proxy_unavailable", "选定路由不可用，请检查代理配置后重试")}
		}
		defer release()
		// 首字节预算：覆盖建连 + 上传 + 收到响应头。收到响应头即停表（Headers），
		// 长流不受影响；Stop 在本次尝试结束时释放。
		//
		// 剩余总预算不足时按剩余收紧：否则最后一次尝试会再白等满 90s，最坏时叠加成
		// 450s。只用 config 值（>0）时才收紧——关掉首字节预算的部署不应被总预算
		// 悄悄打开看门狗。
		firstByteBudget := config.UpstreamFirstByteTimeout
		if firstByteBudget > 0 && !deadlineAt.IsZero() {
			remaining := deadlineAt.Sub(e.now())
			if remaining <= 0 {
				if diag != nil {
					diag.DeadlineHit = true
				}
				attempts := 0
				if diag != nil {
					attempts = diag.Attempts
				}
				return attemptResult{final: requestDeadlineResult(attempts)}
			}
			if remaining < firstByteBudget {
				firstByteBudget = remaining
			}
		}
		watchdog := newFirstByteWatchdog(attemptCtx, firstByteBudget, egress.Identity())
		defer watchdog.Stop()
		httpReq = httpReq.WithContext(watchdog.Context())
		// 上行速率闸门：只包装请求体，不重建请求（ContentLength 必须保留，否则出站
		// 会退化成 chunked，字节形态偏离官方客户端）。小请求不参与判定。
		uplink := AttachUplinkGate(httpReq, firstByteBudget, watchdog.Abort, e.now)
		if diag != nil {
			// 首字节延迟与耗时的基准点：紧贴出站调用。
			diag.UpstreamStart = diag.Now()
			diag.Route = egress.Label
		}
		requeststats.Attempt(ctx)
		finishAttempt := diag.BeginUpstreamAttempt(acc, egress, httpReq, e.Store.FindAny(acc.ID))
		resp, err := client.Do(httpReq)
		finishAttempt(resp, err)
		watchdog.Headers(resp)
		// 先把实测带宽写进线路状态，再挂到诊断上：选路层靠它跨请求记住「哪条线快」，
		// 而 diag 只服务本请求、且可能为 nil。
		//
		// 只在 kbps>0 时写：0 表示本次未采到样本（请求体低于上行闸门门槛，或上传
		// 快到来不及计时），当成 0KB/s 记账会把快线误判成慢线。
		if uplink != nil {
			if kbps := uplink.RateKBps(); kbps > 0 {
				e.Store.RecordProxyUplink(egress, kbps, e.now())
				if diag != nil {
					diag.UpKBps = kbps
				}
			}
			if diag != nil && uplink.Aborted() {
				diag.UplinkAborts++
			}
		}
		if err != nil {
			if isClientGone(ctx) {
				// 客户端已断开（或本请求已被取消）：账号本身没问题，不冷却、也不换号
				// ——换号只会白烧另一个账号的额度。
				// 只记「归类 + 时间」而**不覆盖 last_error 文案**：用户按一下 ESC 不该
				// 把上一次真实故障的文案冲掉，但「这个号最近发生过什么」仍值得留痕。
				ObserveModelAttemptError(attemptCtx, err, e.now())
				release()
				e.recordError(acc, model.ErrorKindClientCanceled, "")
				web.Warn(reqID, fmt.Sprintf("请求已取消（账号 %s）：%v", acc.Name, err))
				return attemptResult{final: errResult(http.StatusBadGateway, "request_canceled", "请求已取消")}
			}
			// 上行速率闸门必须排在 watchdog 之前：两者都会结束 ctx，但闸门是先 cancel
			// 的那个（context.Cause 只保留第一个原因）。判错方向会把「这条线传不动」
			// 误报成「上游慢」，运维会去查错地方。
			if UplinkTooSlow(watchdog.Context()) {
				ObserveModelAttemptUplinkSlow(attemptCtx, e.now())
				release()
				e.recordError(acc, model.ErrorKindConnectionFailed, "上行速率不足")
				web.Warn(reqID, fmt.Sprintf("上行速率不足（账号 %s，线路 %s，%.0f KB/s），换线重试",
					acc.Name, egress.Label, uplinkRateKBps(uplink)))
				return attemptResult{switchAccount: true, avoid: egress.Identity(), uplinkSlow: true}
			}
			if watchdog.Fired() {
				// 线路在预算内没交出首字节。这不是账号的错：**不冷却账号**（24 个账号
				// 共享同一条慢线时，逐个冷却会瞬间清空池子），只把这条线路加入本请求的
				// 回避集合，让下一次换号直接换成换线。
				ObserveModelAttemptTimeout(attemptCtx, e.now())
				release()
				e.recordError(acc, model.ErrorKindConnectionFailed, "上游首字节超时")
				web.Warn(reqID, fmt.Sprintf("上游 %s 内未返回首字节（账号 %s，线路 %s），换线重试",
					config.UpstreamFirstByteTimeout, acc.Name, egress.Label))
				return attemptResult{switchAccount: true, avoid: watchdog.Identity()}
			}
			ObserveModelAttemptError(attemptCtx, err, e.now())
			release()
			if config.CoolOnConnectionFailure {
				e.mark(acc, model.StatusCooling, model.ErrorKindConnectionFailed, "连接失败: "+err.Error())
			} else {
				// 传输层失败（dial / TLS / 写入 / 重置）按定义是线路问题：账号本身
				// 没问题，冷却只会把「线路的锅」记到账号头上、缩小可用池。
				// 线路级止损交给软失败「连续 2 次即隔离」（uplink_slow / transport_reset
				// 都计入），不依赖账号冷却。
				e.recordError(acc, model.ErrorKindConnectionFailed, "连接失败: "+err.Error())
			}
			web.Warn(reqID, fmt.Sprintf("账号 %s 连接失败（线路 %s），换线重试", acc.Name, egress.Label))
			// 连接失败说明这条线路此刻不可用：加入本请求的回避集合，
			// 避免多个账号共享同一条死线时反复等同一个超时。
			return attemptResult{switchAccount: true, avoid: egress.Identity()}
		}
		ConfirmProxyAttemptResponse(attemptCtx, resp)

		if diag != nil {
			diag.Status = resp.StatusCode
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			_ = resp.Body.Close()
			return attemptResult{final: errResult(http.StatusBadGateway, "unexpected_upstream_redirect", "模型端点返回重定向，本次未继续派发，请检查上游地址")}
		}

		if resp.StatusCode >= 400 {
			res := e.handleUpstreamError(attemptCtx, reqID, acc, modelName, isJWT, resp, &b, scope, egress, diag)
			release()
			if res.retrySame {
				continue
			}
			return res
		}

		contentType := resp.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/json"
		}

		// HTTP 200 且为 JSON：先缓冲，处理 HTTP 200 包装的业务错误
		if strings.Contains(contentType, "application/json") {
			limit := maxErrorBodyBytes
			if !stream {
				// 非流式成功正文可能远大于错误信息，不能共用 64 KiB 的错误体上限。
				limit = maxJSONResponseBodyBytes
			}
			// 多读一个字节区分「恰好到上限」与「已被截断」，超限显式失败。
			buffered, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
			_ = resp.Body.Close()
			if err != nil {
				diag.ObserveResponseBody(resp, buffered, err, len(buffered) > limit, "json_body")
				e.bumpFail(acc, model.ErrorKindConnectionFailed)
				web.ReqErr(reqID, fmt.Sprintf("上游 JSON 响应读取失败（账号 %s）", acc.Name))
				return attemptResult{final: errResult(http.StatusBadGateway, "upstream_error", textPreview(err.Error()))}
			}
			if len(buffered) > limit {
				diag.ObserveResponseBody(resp, buffered, nil, true, "json_body")
				e.bumpFail(acc, model.ErrorKindInvalidResponse)
				web.ReqErr(reqID, fmt.Sprintf("上游 JSON 响应超过 %d 字节（账号 %s）", limit, acc.Name))
				return attemptResult{final: errResult(http.StatusBadGateway, "upstream_response_too_large",
					fmt.Sprintf("上游 JSON 响应超过 %d 字节上限", limit))}
			}
			res := e.handleUpstreamJSON(attemptCtx, reqID, acc, modelName, isJWT, stream, resp, buffered, &b, deliver, diag)
			release()
			if res.retrySame {
				continue
			}
			return res
		}

		// SSE 成功：tee 读取流，交付完整后计入 usage
		return e.deliverStream(attemptCtx, reqID, acc, contentType, resp, deliver, diag)
	}

	// 预算耗尽（防御分支：每个 continue 都已各自记账，正常路径不会走到这里）
	if isJWT {
		return attemptResult{final: e.captchaRequired(reqID, "验证码重试次数已耗尽")}
	}
	return attemptResult{switchAccount: true}
}

// maxErrorBodyBytes 错误响应体的读取上限。
//
// 错误分支要整段读进内存做分类，上游或代理异常时可能回任意大的 body。
// 64 KiB 足以容纳业务码与错误消息，不适用于正常的非流式 JSON 正文。
const maxErrorBodyBytes = 64 << 10

// maxJSONResponseBodyBytes 是正常非流式 JSON 的独立内存预算；SSE 仍逐块转发，
// 不受此上限影响。超过预算返回明确的 502，绝不把截断后的正文当成成功交付。
const maxJSONResponseBodyBytes = 16 << 20

// handleUpstreamError 处理上游 >=400 的响应（分类链顺序对齐 PLAN §5.2，不可变）。
func (e *Engine) handleUpstreamError(
	ctx context.Context,
	reqID string,
	acc *model.Account,
	modelName string,
	isJWT bool,
	resp *http.Response,
	b *attemptBudget,
	scope *RiskScope,
	egress store.ProxyEgress,
	diag *ReqDiag,
) attemptResult {
	body, complete, err := ReadErrorResponseWithCompletion(resp, diag, "error_body")
	_ = resp.Body.Close()
	if err != nil {
		if isClientGone(ctx) {
			// 同上的取消语义：读错误体被取消不代表账号有问题。
			e.recordError(acc, model.ErrorKindClientCanceled, "")
			web.Warn(reqID, fmt.Sprintf("读上游错误体时请求已取消（账号 %s）：%v", acc.Name, err))
			return attemptResult{final: errResult(http.StatusBadGateway, "request_canceled", "请求已取消")}
		}
		// 读不出错误体：按连接失败处理
		e.mark(acc, model.StatusCooling, model.ErrorKindConnectionFailed, "连接失败: "+err.Error())
		return attemptResult{switchAccount: true}
	}
	text := string(body)
	if complete {
		ObserveProxyAttempt(ctx, resp.StatusCode, UpstreamBusinessCode(text), false, e.now())
	}

	// 1) 验证码挑战（响应头 / code=3007 / F001 与文本仅限 400/403）
	// 即使配置允许跳过，真实挑战仍按验证码错误有界重试，不能误标账号鉴权失败。
	if isJWT && IsCaptchaError(text, resp.StatusCode, resp.Header) {
		e.Captcha.Invalidate()
		b.captcha++
		e.recordError(acc, model.ErrorKindCaptchaFailed, "上游拒绝验证码 HTTP "+fmt.Sprint(resp.StatusCode))
		web.Warn(reqID, fmt.Sprintf("账号 %s 验证码失效，刷新重试（第 %d 次）", acc.Name, b.captcha))
		if b.captcha >= MaxCaptchaRetries {
			detail := "上游连续拒绝验证码"
			if hasCaptchaChallengeHeader(resp.Header) {
				detail = "上游持续返回验证码挑战"
			}
			return attemptResult{final: e.captchaRequired(reqID, detail)}
		}
		return attemptResult{retrySame: true}
	}

	// 2) 鉴权失败是强信号（JWT 上游为裸 401 空 body；api.z.ai 为 type=1000/1001/1003）
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		e.mark(acc, model.StatusInvalid, model.ErrorKindAuthFailed,
			fmt.Sprintf("鉴权失败 HTTP %d", resp.StatusCode))
		web.Warn(reqID, fmt.Sprintf("账号 %s 鉴权失败 %d，切换下一个%s", acc.Name, resp.StatusCode, ErrorDetail(text)))
		return attemptResult{switchAccount: true}
	}

	// 3) 402 → 该模型耗尽
	if resp.StatusCode == http.StatusPaymentRequired {
		e.markModelExhausted(acc, modelName, fmt.Sprintf("%s 額度已用完", orCurrent(modelName)), quotaMinimumWait(UpstreamBusinessCode(text)))
		web.Warn(reqID, fmt.Sprintf("账号 %s 的 %s 額度用完，切換下一個%s", acc.Name, orCurrent(modelName), ErrorDetail(text)))
		e.fireRefresh(acc)
		return attemptResult{switchAccount: true}
	}

	// 4) 3008/3009/3010：并发准入限制，使用独立有限预算，不冷却或换号。
	if IsModelConcurrencyLimit(resp.StatusCode, text) {
		// 账号状态不变，但这次失败要留痕（并发准入是模型级限制，与账号健康无关）。
		e.recordError(acc, model.ErrorKindModelBusy, "模型并发准入受限 HTTP 429 code="+ModelConcurrencyCode(resp.StatusCode, text))
		// 实验开关（默认关）：原地重试 N 次后换号。3009 是准入限制、不是账号健康
		// 问题，所以换号也不冷却账号；请求级上界仍由 MaxAccountAttempts 兜住。
		if config.BusySwitchAfter > 0 && b.busy >= config.BusySwitchAfter {
			web.Warn(reqID, fmt.Sprintf("模型并发准入受限 %d 次，换号重试%s", b.busy, ErrorDetail(text)))
			return attemptResult{switchAccount: true}
		}
		if b.busy < len(e.BusyRetryDelays) {
			delay := e.BusyRetryDelays[b.busy]
			b.busy++
			web.Warn(reqID, fmt.Sprintf("模型并发准入受限，%g s 后重试（账号仍可用）%s", delay.Seconds(), ErrorDetail(text)))
			if !sleepCtx(ctx, delay) {
				return attemptResult{final: errResult(http.StatusServiceUnavailable, "canceled", "请求已取消")}
			}
			return attemptResult{retrySame: true}
		}
		web.Warn(reqID, fmt.Sprintf("模型并发准入持续受限（账号 %s），保留账号状态%s", acc.Name, ErrorDetail(text)))
		return attemptResult{final: runResult{
			Status: resp.StatusCode,
			Body:   passthroughBodyWithType(text, "upstream_rate_limit"),
		}}
	}

	// 5) 529 / 业务码 1305：平台服务过载。必须排在 429 分支之前——官方错误码表把
	// 1305 标成 429，若先过 429 分支，一次平台过载就会被当成「该账号被限速」而挨上
	// 30→60→120→300s 的递进冷却，整池健康账号会被逐个踢出调度。
	//
	// 官方定义 1305 属于「平台服务过载，与单一账户的调用行为无直接关系」（1302 才是
	// 账户维度的速率限制）。因此这里既不标账号状态、也不换号：换号救不了过载，冷却
	// 只会缩小可用池。只按自己的档位退避重试，用尽后原样透传——让上层看到上游原始的
	// 529 与 1305 文案，而不是被改写成别的错误。
	//
	// 判据走 IsUpstreamOverload 而非直接比 429：上游在 Anthropic 兼容面用 529 承载
	// 1305（线上 30 次实测全部如此），只看 429 会整类漏掉。此处刻意不 bumpFail：
	// 平台过载不是账号的错，与 402/429 一致。
	if IsUpstreamOverload(resp.StatusCode, text) {
		code := orDash(UpstreamBusinessCode(text))
		// 账号状态、冷却、失败计数都不动，但这次失败要留痕——否则前台无从得知
		// 「这个号刚才失败过，而且是平台过载」。
		e.recordError(acc, model.ErrorKindUpstreamOverload,
			fmt.Sprintf("上游平台过载 HTTP %d code=%s", resp.StatusCode, code))
		if b.overload < len(e.OverloadRetryDelays) {
			delay := JitteredDelay(e.OverloadRetryDelays[b.overload])
			b.overload++
			web.Warn(reqID, fmt.Sprintf("上游平台过载 HTTP %d code=%s，%g s 后原地重试（账号状态不变）%s",
				resp.StatusCode, code, delay.Seconds(), ErrorDetail(text)))
			if !sleepCtx(ctx, delay) {
				return attemptResult{final: errResult(http.StatusServiceUnavailable, "canceled", "请求已取消")}
			}
			return attemptResult{retrySame: true}
		}
		web.Warn(reqID, fmt.Sprintf("上游平台过载持续（账号 %s），原样透传 HTTP %d code=%s%s",
			acc.Name, resp.StatusCode, code, ErrorDetail(text)))
		return attemptResult{final: runResult{
			Status: resp.StatusCode,
			Body:   passthroughBodyWithType(text, "upstream_error"),
		}}
	}

	// 6) 429：官方用量上限码族 → 该模型耗尽；其余瞬时限流 → 先原地重试，用尽才冷却换号
	if resp.StatusCode == http.StatusTooManyRequests {
		if quotaExhaustedCodes[UpstreamBusinessCode(text)] {
			e.markModelExhausted(acc, modelName, fmt.Sprintf("%s 額度/用量上限已達", orCurrent(modelName)), quotaMinimumWait(UpstreamBusinessCode(text)))
			web.Warn(reqID, fmt.Sprintf("账号 %s 的 %s 觸發用量上限，切換下一個%s", acc.Name, orCurrent(modelName), ErrorDetail(text)))
			e.fireRefresh(acc)
			return attemptResult{switchAccount: true}
		}
		// 瞬时限流的窗口可能只有数秒，先给同一账号一次原地重试的机会。不给多次：
		// 池子里通常还有别的账号，换号成本是百毫秒级，而每次原地等待都是确定的
		// 秒级延迟，且大概率仍然失败、最后照样要换号。
		if b.rate < MaxRateLimitRetries {
			b.rate++
			delay := JitteredDelay(e.RateLimitRetryDelay)
			web.Warn(reqID, fmt.Sprintf("账号 %s 被瞬时限流 429，%g s 后原地重试", acc.Name, delay.Seconds()))
			if !sleepCtx(ctx, delay) {
				return attemptResult{final: errResult(http.StatusServiceUnavailable, "canceled", "请求已取消")}
			}
			return attemptResult{retrySame: true}
		}
		secs, streak := e.markRateLimited(acc, "上游限流 HTTP 429")
		web.Warn(reqID, fmt.Sprintf("账号 %s 连续第 %d 次被限流，冷却 %d s 后切换下一个",
			acc.Name, streak, secs))
		return attemptResult{switchAccount: true}
	}

	// 7) 503 → 按连续次数递进冷却换号（默认 30/60/120s，可后台配置；超阶梯封顶
	//    CoolingSeconds）。固定 300s 的年代，一次上游抖动会把整池在几十秒内冷却
	//    清空（2026-09-20 事故）。日志带 body 预览：503 的关键信息（是 z.ai 侧
	//    还是线路侧的 5xx）在 body 里，只记状态码不可见。
	if resp.StatusCode == http.StatusServiceUnavailable {
		errMsg := "上游服務不可用 HTTP 503: " + ErrorPreview(text)
		secs, streak := e.markUpstreamUnavailable(acc, errMsg)
		web.Warn(reqID, fmt.Sprintf("账号 %s 上游返回 503（連續第 %d 次），冷卻 %d s 並切換下一個: %s",
			acc.Name, streak, secs, ErrorPreview(text)))
		return attemptResult{switchAccount: true}
	}

	// 8) 405 + 风控文案：先分清「线路级」还是「请求级」，再决定要不要惩罚账号。
	//
	// 线路级（换条线即成功——2026-10-17 日志里 405 过的账号换线后 5/5 恢复）
	// → 只换线、不冷却账号；同号在**不同线路**上仍 405 才升级到阶梯冷却。
	//
	// 请求级（同一 body 在 N 条**命中时仍干净**的不同线路上都吃同一风控信号）
	// → 达到本地停止继续换号的保护阈值；N 由配置给出（默认 3）。判定单位是线路而
	// 不是账号：按账号计数会把「抽到两条脏线」误判成「内容被拒」（9 次判定 8 次错）。
	// 处置（账号级标记模型，见 riskscope.go 头注释）：停止换号、保留本请求已施加的
	// 风控冷却、登记重放防护（同内容 TTL 内直接快速失败，阻止标记扩散）。
	//
	// 先看 body 再看状态码：405 在本项目里有三种完全不同的含义——风控拦截、计费接口
	// 的重复查询、以及 JWT 账号缺顶层 system 注入时上游回的 405。最后一种是**我方构造
	// 请求的缺陷**（见 body.go / upstream/request.go 的说明），换号与冷却都没用，每个
	// 账号都会一样地失败；只看状态码冷却会把它变成对账号的集体惩罚。请求级判定是同一
	// 思路的延伸：当身份不是变量时，别惩罚身份。
	if resp.StatusCode == http.StatusMethodNotAllowed && model.IsRiskControlBody(text) {
		preview := ErrorPreview(text)
		// 顺序不能反：先读「这一枪之前该线路是否已脏」，再落本次 405。
		// 若先落库再读，本枪自己触发的隔离会把自己算成脏线，请求级永远凑不满阈值。
		lineKey := egress.LineKey()
		lineDirty := e.Store.Line405Blocked(egress, e.now())
		if d := e.Store.RecordLine405(egress, e.now()); d.Action == "quarantine" {
			web.Warn(reqID, fmt.Sprintf("线路 %s 连续 %d 次 405，隔离至 %s；本请求改换线路重试",
				egress.Label, d.Strikes, d.Until.Format(time.RFC3339)))
		}
		if scope.Verdict(acc, lineKey, lineDirty) {
			// 判定成立：**N 条不同且命中时仍干净的线路**都被同一内容拒 —— 冷却动作与
			// 账号级相同（MarkRiskControl 内部落证据章），差别只在后续：停止换号 +
			// 登记重放防护，让同内容请求在窗口内直接失败。
			secs, streak, invalid := MarkRiskControl(e.Store, acc,
				"上游风控拦截 HTTP 405（請求級）: "+preview, e.now(), RiskAttempt{RequestID: reqID, Egress: egress})
			if e.replay != nil {
				e.replay.Record(scope.ContentKey())
			}
			if invalid {
				web.Warn(reqID, fmt.Sprintf("账号 %s 连续第 %d 次命中风控（請求級，HTTP %d，%s），已置為失效待人工處理；同內容 %d s 內直接拒絕",
					acc.Name, streak, resp.StatusCode, preview, ReplayGuardTTL))
			} else {
				web.Warn(reqID, fmt.Sprintf("已達本地風控重試保護閾值（已在 %d 條線路上復現、%d 個帳號，HTTP %d，%s），停止換號；冷卻保留（本地階梯保護，%d s），同內容 %d s 內直接拒絕",
					scope.Lines(), scope.Accounts(), resp.StatusCode, preview, secs, ReplayGuardTTL))
			}
			return attemptResult{final: withRetryAdvice(runResult{
				Status: resp.StatusCode,
				Body:   passthroughBodyWithType(text, "upstream_error"),
			}, e.replay.Remaining(scope.ContentKey()))}
		}
		attemptInfo := RiskAttempt{RequestID: reqID, Egress: egress}
		// 首次（或同一条脏线的重复）405 归因于线路：只换线，不冷却账号。
		// 只有同号换过一条线仍然 405 时，才升级到阶梯冷却（NoteAccount405 返回 false）。
		lineAttributed := egress.Mode == "proxy" && config.RiskCoolOnFirst == 0 &&
			e.Store.NoteAccount405(acc.ID, egress.Identity(), e.now())
		if lineAttributed {
			NoteRiskControlWithoutCooling(e.Store, acc,
				"上游风控拦截 HTTP 405（线路归因）: "+preview, e.now(), attemptInfo)
			web.Warn(reqID, fmt.Sprintf("账号 %s 命中风控（HTTP 405，线路 %s），本次只换线、不冷却账号",
				acc.Name, egress.Label))
		} else {
			secs, streak, invalid := MarkRiskControl(e.Store, acc,
				"上游风控拦截 HTTP 405: "+preview, e.now(), attemptInfo)
			if invalid {
				web.Warn(reqID, fmt.Sprintf("账号 %s 连续第 %d 次命中风控（HTTP %d，%s），已置為失效待人工處理",
					acc.Name, streak, resp.StatusCode, preview))
			} else {
				web.Warn(reqID, fmt.Sprintf("账号 %s 第 %d 次命中风控（HTTP %d，%s），冷却 %d s 并换线路重试",
					acc.Name, streak, resp.StatusCode, preview, secs))
			}
		}
		// 换线：与 408/524 同一条出路。直连没有线路可换，avoid 留空。
		res := attemptResult{switchAccount: true}
		if egress.Mode == "proxy" && egress.Identity() != "" {
			res.avoid = egress.Identity()
		}
		return res
	}

	// 8.5) 边缘/代理超时（408/524）：与账号无关，换一条线路重试有限次；预算用尽
	// 才原样透传。慢线路上这类失败换线通常直接成功，原样透传只会让用户白等。
	if timeoutStatus(resp.StatusCode) && b.timeout < config.UpstreamTimeoutRetries {
		b.timeout++
		web.Warn(reqID, fmt.Sprintf("上游 HTTP %d（账号 %s），换线重试（第 %d 次）",
			resp.StatusCode, acc.Name, b.timeout))
		return attemptResult{switchAccount: true, avoid: egress.Identity(), timeoutRetry: true}
	}

	// 9) 其余错误：非已知信号，不做账号状态推断，直接原样继承上游响应
	e.bumpFail(acc, model.ErrorKindUpstreamError)
	// 日志带上业务码与截断预览：只记状态码时，1305 / 风控这类「关键信息在 body 里」
	// 的失败在日志里完全不可见。
	web.ReqErr(reqID, fmt.Sprintf("上游错误 HTTP %d（账号 %s）: %s",
		resp.StatusCode, acc.Name, ErrorPreview(text)))
	return attemptResult{final: runResult{
		Status: resp.StatusCode,
		Body:   passthroughBodyWithType(text, "upstream_error"),
	}}
}

// handleUpstreamJSON 处理 HTTP 200 且 content-type 为 JSON 的响应：
// ZCode 的业务错误有时仍使用 HTTP 200，不能当成 Anthropic 成功回應。
func (e *Engine) handleUpstreamJSON(
	ctx context.Context,
	reqID string,
	acc *model.Account,
	modelName string,
	isJWT bool,
	stream bool,
	resp *http.Response,
	buffered []byte,
	b *attemptBudget,
	deliver DeliverFunc,
	diag *ReqDiag,
) attemptResult {
	contentType := resp.Header.Get("Content-Type")
	text := string(buffered)
	code := UpstreamBusinessCode(text)
	ObserveModelAttemptJSONError(ctx, code, e.now())
	if stream || (code != "" && code != "0") {
		diag.ObserveResponseBody(resp, buffered, nil, false, "json_body")
	}

	switch {
	case code == "1005":
		e.markModelExhausted(acc, modelName, fmt.Sprintf("%s 每日額度已用完", orCurrent(modelName)))
		web.Warn(reqID, fmt.Sprintf("帳號 %s 的 %s 每日額度用完，切換下一個%s", acc.Name, orCurrent(modelName), ErrorDetail(text)))
		e.fireRefresh(acc)
		return attemptResult{switchAccount: true}

	case isJWT && code == "3007":
		e.Captcha.Invalidate()
		b.captcha++
		e.recordError(acc, model.ErrorKindCaptchaFailed, "上游拒絕驗證碼 code=3007")
		web.Warn(reqID, fmt.Sprintf("帳號 %s 驗證碼失效，刷新重試（第 %d 次）%s", acc.Name, b.captcha, ErrorDetail(text)))
		if b.captcha >= MaxCaptchaRetries {
			return attemptResult{final: e.captchaRequired(reqID, "上游連續拒絕驗證碼")}
		}
		return attemptResult{retrySame: true}

	case code != "" && code != "0":
		e.bumpFail(acc, model.ErrorKindUpstreamError)
		web.ReqErr(reqID, fmt.Sprintf("上游業務錯誤 code=%s（帳號 %s）", code, acc.Name))
		return attemptResult{final: runResult{
			Status: http.StatusBadGateway,
			Body: map[string]any{"error": map[string]any{
				"message": MessageFromJSON(text, buffered),
				"type":    "upstream_error",
				"code":    code,
			}},
		}}

	case stream:
		e.bumpFail(acc, model.ErrorKindInvalidResponse)
		web.ReqErr(reqID, fmt.Sprintf("上游串流請求返回非 SSE JSON（帳號 %s）", acc.Name))
		return attemptResult{final: errResult(http.StatusBadGateway, "invalid_upstream_response", "上游未返回有效的 SSE 串流")}
	}

	// 成功（业务码缺失 / 0）：交付缓冲体
	e.success(acc)
	usage := NewUsageCollector(strings.Contains(contentType, "text/event-stream"))
	usage.Feed(buffered)
	usage.Finish()
	err := deliver(Delivery{
		StatusCode:  http.StatusOK,
		ContentType: contentType,
		Header:      http.Header{},
		Body:        bytes.NewReader(buffered),
	})
	return e.finishDelivery(ctx, reqID, acc, usage, err, diag)
}

// deliverStream 交付 SSE 流式响应；usage 随读取同步收集，客户端完整接收后计入。
func (e *Engine) deliverStream(ctx context.Context, reqID string, acc *model.Account, contentType string, resp *http.Response, deliver DeliverFunc, diag *ReqDiag) attemptResult {
	e.success(acc)
	usage := NewUsageCollector(strings.Contains(contentType, "text/event-stream"))
	err := deliver(Delivery{
		StatusCode:  resp.StatusCode,
		ContentType: contentType,
		Header:      resp.Header,
		Body:        &teeReader{r: resp.Body, c: usage, diag: diag, now: e.now},
	})
	_ = resp.Body.Close()
	res := e.finishDelivery(ctx, reqID, acc, usage, err, diag)
	var undelivered *NothingDeliveredError
	if errors.As(err, &undelivered) {
		// 客户端一个字节都没收到：这次尝试完全不可见，换号重打。
		// 记账与诊断已在 finishDelivery 里完成（断流计数、账号回避、[#] 行）。
		out := attemptResult{switchAccount: true, streamEarlyTruncate: true}
		if egress, ok := ProxyAttemptEgress(ctx); ok {
			out.avoid = egress.Identity()
		}
		return out
	}
	return res
}

// finishDelivery 交付收尾：累计 usage 并写日志。
//
// 「能不能计入」的判据是上游有没有交出终值（UsageComplete），不是客户端有没有把流读完。
// zcode 编辑器这类客户端收到 finish_reason 就立刻关流是常态，此时 message_delta 的终值
// 已经到手，用量是准的；若沿用旧的「客户端没读完就不计入」，账号用量会系统性少算
// （线上曾漏计一次 57,352 output token 的生成，详见
// docs/analysis-flash-30min-stream-cut.md §5）。usage 不完整时仍旧不计入。
func (e *Engine) finishDelivery(ctx context.Context, reqID string, acc *model.Account, usage *UsageCollector, err error, diag *ReqDiag) attemptResult {
	var attemptEgress []store.ProxyEgress
	if egress, ok := ProxyAttemptEgress(ctx); ok {
		attemptEgress = append(attemptEgress, egress)
	}
	// 中断也须冲刷已经收齐但没有尾空行的事件；半截 JSON 不会被算成终值。
	usage.Finish()
	if err != nil {
		requeststats.Fail(ctx)
	}
	if diag == nil {
		// 防御：单测可以只关心状态机而不提供诊断容器。
		diag = &ReqDiag{clock: e.now}
	}
	if err != nil {
		diag.Usage = usage.AsDict()
		diag.UsageComplete = usage.UsageComplete()
		diag.ErrText = err.Error()
		// 只统计「上游侧掐断」并驱动线路级止血：这个出口同时承载「客户端写失败/
		// 断开」（客户端收到 finish_reason 就关流是常态），把那种也算进去会让计数
		// 失真。判据沿用仓库既有的 isClientGone(ctx)——ctx 结束即客户端侧，不是
		// 上游掐断；这也与日志里 `context canceled` 与 `unexpected EOF` 的区分口径
		// 一致。
		//
		// RecordUpstreamTruncate 在账号级纯观测计数（不冷却、不换号、不改 Status，
		// 把上游的墙记成账号故障＝集体惩罚）之外，另做两级**线路向**止血：账号短
		// 回避（仅选号软过滤）与线路 N 连击熔断（移除线路+改派，见其注释）。
		// fireRefresh 同步额度快照：断流的账号额度读数停在旧值，刷新后选号不再
		// 被「幽灵最富」黏住；刷新失败仅记 last_error，不影响请求结果。
		//
		// 上游 error 事件同样不计：它能完整到达说明线路没有掐断（见 UpstreamErrorEvent）。
		// 网关主动映射的业务失败（如上下文超限已向客户端发错误事件）也不计：
		// 它不是线路掐断，但仍按失败记账并保留已完整到达的用量。
		upstreamEvent := IsUpstreamErrorEvent(err)
		businessFailure := IsBusinessFailure(err)
		if !isClientGone(ctx) && !upstreamEvent && !businessFailure {
			diag.TruncTotal = RecordUpstreamTruncate(e.Store, acc, e.now(), attemptEgress...)
			// 同内容重试要能绕开这条线：记下「这份内容 + 这条线路」，
			// 客户端几秒后的重试会整线避让（见 truncateguard.go）。
			if len(attemptEgress) > 0 && attemptEgress[0].Mode == "proxy" {
				e.truncateRetry.Note(diag.ContentKey(), attemptEgress[0].Identity(), e.now())
			}
			e.fireRefresh(acc)
		}
		label := "流传输中断"
		if upstreamEvent {
			label = "上游在流中返回错误事件"
		} else if businessFailure {
			label = "业务失败（已向客户端发送错误事件）"
		}
		if usage.UsageComplete() {
			got := e.accumulateUsage(acc, usage)
			web.ReqErr(reqID, fmt.Sprintf("%s，上游 usage 已完整，仍计入 %d tok: %v", label, got.Output, err))
		} else {
			web.ReqErr(reqID, fmt.Sprintf("%s: %v", label, err))
		}
		// abort 策略：交付已开始但要求直接断开连接（不补帧）。记账照旧，
		// 只是把「怎么收尾」交给 HTTP 层用 panic(http.ErrAbortHandler) 完成。
		var aborted *AbortedDeliveryError
		if errors.As(err, &aborted) {
			return attemptResult{final: runResult{Delivered: true, AbortConnection: true}}
		}
		return attemptResult{final: runResult{Delivered: true}}
	}
	got := e.accumulateUsage(acc, usage)
	diag.Usage = got
	diag.UsageComplete = usage.UsageComplete()
	// 完整成功交付：清零该线路的「连续断流」计数（熔断以「无一次完整成功的连击」
	// 为判据）。必须在这里而不是 MarkSuccess——后者在流开始读取前被调用。
	ResetLineTruncate(e.Store, acc, attemptEgress...)
	ObserveProxyAttempt(ctx, http.StatusOK, "", usage.responseComplete(), e.now())
	web.ReqOk(reqID, got.Output)
	return attemptResult{final: runResult{Delivered: true}, quotaRecovered: ctx.Err() == nil && usage.responseComplete()}
}

// accumulateUsage 把一次交付的 token 用量累加到账号上，返回本次用量。
//
// 用量累加必须在 store 锁内对「当前」对象做：acc 是 Select 交出的账号副本，
// 改副本不落库，也会与并发的额度刷新/领取回写相撞。
func (e *Engine) accumulateUsage(acc *model.Account, usage *UsageCollector) model.Usage {
	got := usage.AsDict()
	_, _ = e.Store.Update(acc.Provider, acc.ID, func(live *model.Account) {
		live.AccumulateTokens(got)
	})
	return got
}

// ── 账号状态标记（对齐 Python 版 _mark / _mark_model_exhausted）──────────────
//
// MarkAccount / MarkModelExhausted 同时导出，供 asyncpool 复用同一套状态机；
// 两条请求路径对同一账号必须标出相同状态（曾因 asyncpool 自行实现而分歧）。

// MarkAccount 设置账号状态并记下这次失败的归类；status 为 cooling 时按配置写入
// 冷却截止时间。
//
// 持有实际出站快照，在 store 锁内核对凭据后修改；不能让旧身份失败覆盖重新登录。
//
// kind 必填而不是可选（见 classify.go「最近错误」一节）：账号状态与错误归类在同一次
// 写入里落库，既省一次持久化，也避免两处对同一次失败给出不同分类。
func MarkAccount(st *store.Store, expected *model.Account, status, kind, errMsg string, now time.Time) {
	_, _ = st.UpdateForRequest(expected, func(acc *model.Account) {
		acc.Status = status
		if status == model.StatusCooling {
			until := float64(now.Add(time.Duration(config.CoolingSeconds)*time.Second).UnixNano()) / 1e9
			acc.CoolingUntil = &until
		}
		StampAccountError(acc, kind, errMsg, now)
	})
}

// isStrongStatus 判断账号状态是否强于「额度信号」能改写的范围。
//
// invalid 需要人工介入、cooling 处于冷却窗口、disabled 是管理员主动停用：三者都与
// 「当前额度用没用完」无关。配额信号（402 / 200+1005 / 429 上限码族）不得把它们
// 刷回 active —— 否则并发下刚被判失效的账号会被另一条请求放回轮询。
func isStrongStatus(status string) bool {
	switch status {
	case model.StatusInvalid, model.StatusCooling, model.StatusDisabled:
		return true
	}
	return false
}

// isClientGone 判断本次失败是否源于客户端侧（客户端断开、客户端自己的 deadline
// 到期、服务停机）——判据是「请求 ctx 是否已经结束」，而不是错误链里出现了哪个
// 错误值。
//
// 这与账号健康无关：据此冷却账号会把一个完好的账号踢出池子整整一轮冷却时长，
// 而一次客户端中断最多可连锁影响 MaxAccountAttempts 个账号。
//
// ⚠️ 不要改回 errors.Is(err, context.DeadlineExceeded)：Go 的 net.Dialer 把
// Timeout 实现为 context deadline，Transport 的响应头超时同样携带该错误值
// （本机 Go 1.25 实测），于是「拨号 30s 超时」「120s 等不到响应头」这类
// 线路/上游故障也会命中——账号不冷却、坏线路不被标记，且客户端收到误导性的
// 502「请求已取消」（线上日志：代理连接超时 13 次全部被误判）。这些场景属于
// 连接失败，必须落入冷却换号分支；只有 ctx 真的结束才算客户端侧取消。
func isClientGone(ctx context.Context) bool {
	return ctx.Err() != nil
}

// MarkModelExhausted 只停用已耗尽的请求模型；所有已知模型皆耗尽时才停用整号。
// 账号已处于强状态时只更新模型耗尽清单，不动账号状态与冷却窗口。
//
// 整段读改写都在 store 锁内完成——包括 isStrongStatus 守卫与对 Quota 的遍历。
// 这两处都需要读「当下」的值：守卫若在锁外判定，判定与写入之间仍有一个窗口，
// 另一路请求足以把刚判 invalid 的账号刷回可用。
//
// 错误归类固定为 quota_exhausted：本函数的全部调用点（402、429 上限码族、200+1005）
// 都是额度/用量上限这一件事，kind 由函数语义唯一确定，故不开放成参数。
func MarkModelExhausted(st *store.Store, expected *model.Account, modelName any, errMsg string, now time.Time) {
	if err := st.MarkQuotaExhausted(expected, model.NormalizeModelName(modelName), errMsg, now, 0); err != nil {
		web.Warn("gateway", "保存模型耗尽状态失败: "+err.Error())
	}
}

func (e *Engine) mark(acc *model.Account, status, kind, errMsg string) {
	MarkAccount(e.Store, acc, status, kind, errMsg, e.now())
}

func (e *Engine) markModelExhausted(acc *model.Account, modelName any, errMsg string, minimum ...time.Duration) {
	var wait time.Duration
	if len(minimum) > 0 {
		wait = minimum[0]
	}
	if err := e.Store.MarkQuotaExhausted(acc, model.NormalizeModelName(modelName), errMsg, e.now(), wait); err != nil {
		web.Warn("gateway", "保存模型耗尽状态失败: "+err.Error())
	}
}

func quotaMinimumWait(code string) time.Duration {
	switch code {
	case "1113", "1309", "1311": // 欠费、套餐过期、不包含模型，不按短时窗口频繁重试。
		return store.APIKeyQuotaLongWait
	}
	return 0
}

// recordError 写一次「最近错误」，不改账号状态、不计失败次数。
// 用于「该失败不影响账号可用性」的分类：平台过载、并发准入、验证码、客户端取消。
func (e *Engine) recordError(acc *model.Account, kind, detail string) {
	RecordAccountError(e.Store, acc, kind, detail, e.now())
}

// markRateLimited 瞬时限流的递进冷却，返回（本次冷却秒数, 累加后的连续次数）。
//
// 连续次数必须取返回值：acc 是 Select 交出的账号副本，MarkRateLimited 更新的是
// store 内的 live 对象，读 acc.RateLimitStreak 只会拿到旧值（线上曾把「第 1 次」
// 打成「第 0 次」；asyncpool 侧一直用的就是返回值）。
func (e *Engine) markRateLimited(acc *model.Account, errMsg string) (int, int) {
	return MarkRateLimited(e.Store, acc, errMsg, e.now())
}

// markUpstreamUnavailable 上游 503 的递进冷却，返回（本次冷却秒数, 累加后的连续次数）。
// 与 markRateLimited 同理：streak 只能取返回值（acc 是 Select 交出的副本）。
func (e *Engine) markUpstreamUnavailable(acc *model.Account, errMsg string) (int, int) {
	return MarkUpstreamUnavailable(e.Store, acc, errMsg, e.now())
}

// MarkSuccess 记录一次成功调用：累计调用次数与最后使用时间、清零三个「连续失败」
// 计数、并把 cooling/exhausted 复位为 active（有成功响应即证明账号当前可用）。
//
// 导出供 async 池复用：两条请求路径对同一账号必须记出相同的统计与状态，否则后台
// 用量页会漏算 async 流量，冷却到期的账号也只能等下一轮额度轮询才恢复调度。
//
// ⚠️ 三个 Reset*Streak 是本仓库相对上游的实现（上游版本只记 UseCount/LastUsedAt
// 与状态复位）。任何上游同步都不得把它们删掉：漏掉后「冷却到期 + 一次成功」不会
// 把限流/风控/503 的连续计数归零，下一次失败会直接跳到高位冷却档。
func MarkSuccess(st *store.Store, expected *model.Account, now time.Time) {
	ts := float64(now.UnixNano()) / 1e9
	_, _ = st.Update(expected.Provider, expected.ID, func(live *model.Account) {
		live.UseCount++
		live.LastUsedAt = &ts
		// 已完成调用照常计数；旧凭据成功不能证明新身份恢复，也不能解除人工操作。
		if !live.AcceptsRequestResult(expected) {
			return
		}
		// 迟到的成功不能证明账号已恢复：请求在冷却生效**之前**选中账号、在冷却期间才
		// 返回 200（同账号并发很常见，async 的窗口更是整条流的时长）。此时照旧复位
		// 会冲掉并发请求刚施加的风控/限流/503 冷却与连击，阶梯永远升不上去
		// （PLAN §5.13「冷却到期后成功才归零」）。失效是人工处置终态，同样不动。
		if live.Status == model.StatusInvalid ||
			(live.Status == model.StatusCooling && live.CoolingUntil != nil && ts < *live.CoolingUntil) {
			return
		}
		// 成功即认为限流窗口已过：清零连续计数，下一次再被限流从最短档重新起算。
		// 必须对 live 调用——对副本清零不会落库，会出现「一边归零、一边继续递增」。
		// 风控计数同理：冷却到期后能真正打通一次，说明这次拦截是偶发的，回到最低档。
		// 503 计数同理：上游链路真正恢复了一次，下次抖动从最短档重新起算。
		ResetRateLimitStreak(live)
		ResetRiskControlStreak(live)
		ResetUpstream503Streak(live)
		if live.Status == model.StatusCooling || live.Status == model.StatusExhausted {
			live.Status = model.StatusActive
		}
	})
}

// success 记录成功调用的账号状态；并异步触发一次额度刷新
// （对齐 Python 200 成功路径的 create_task(_safe_refresh)）。
// 额度刷新仍只属于 engine：async 池不触发额度轮询。
func (e *Engine) success(acc *model.Account) {
	MarkSuccess(e.Store, acc, e.now())
	e.fireRefresh(acc)
}

// bumpFail 记一次失败计数，并一并写下这次失败的归类。
// kind 必填：调用点都是「已知分类但不需要改账号状态」的出口，漏给会编译失败。
//
// 刻意不覆盖 LastError 文案：LastError 的既有契约是「带可读文案的失败原因」，由
// MarkAccount / MarkModelExhausted / MarkRateLimited 负责写。这里只补归类与时间，
// 保持 last_error 语义不变（store 侧用 last_error == nil 表示账号已恢复健康）。
func (e *Engine) bumpFail(acc *model.Account, kind string) {
	now := e.now()
	_, _ = e.Store.UpdateForRequest(acc, func(live *model.Account) {
		live.FailCount++
		StampAccountError(live, kind, "", now)
	})
}

// fireRefresh 触发额度刷新（M3 接入 quota 包；仅 JWT 账号，对齐 _safe_refresh）。
// 只读账号上的两个不变量字段（provider / mode）；quota 内部会按 ID 重新取快照，
// 因此这里传副本是安全的。
func (e *Engine) fireRefresh(acc *model.Account) {
	if e.OnQuotaRefresh == nil {
		return
	}
	if acc.Provider != model.ProviderZai || acc.Mode != "jwt" {
		return
	}
	go e.OnQuotaRefresh(acc)
}

// captchaRequired 验证码不可用的统一 503 响应。
func (e *Engine) captchaRequired(reqID, detail string) runResult {
	web.ReqErr(reqID, "验证码不可用: "+detail)
	return errResult(http.StatusServiceUnavailable, "captcha_required",
		"自动验证码暂时失败，请稍后重试；如仍失败再打开后台 /admin/captcha")
}

// ── 小工具 ──────────────────────────────────────────────────────────────────

// sleepCtx 等待 delay 或 ctx 结束；返回 false 表示请求已被取消。
// 所有重试等待都走这里：等待期间客户端可能已经断开，继续重试只是白烧上游配额。
func sleepCtx(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

// marshalJSON 与 Python json.dumps(ensure_ascii=False) 对齐：不转义 HTML 字符。
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// teeReader 在读取时同步餵入 usage 收集器，并把「首字节 / 最大 chunk 间隔 / 总字节数」
// 记进诊断容器（读上游 body 的唯一必经点；非流式缓冲交付不经这里）。
type teeReader struct {
	r    io.Reader
	c    *UsageCollector
	diag *ReqDiag
	now  func() time.Time
}

func (t *teeReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.c.Feed(p[:n])
		if t.diag != nil {
			if t.now != nil {
				t.diag.MarkRead(t.now(), n)
			} else {
				t.diag.MarkRead(time.Now(), n)
			}
		}
	}
	if err == io.EOF {
		t.c.Finish()
		if streamErr := t.c.StreamError(); streamErr != nil {
			// 将协议层的提前结束变成读取错误，三种同步交付器都走已有的中断收尾。
			err = streamErr
		}
	}
	return n, err
}

func shallowCopyBody(body map[string]any) map[string]any {
	out := make(map[string]any, len(body)+1)
	maps.Copy(out, body)
	return out
}

func bodyBool(body map[string]any, key string) bool {
	b, _ := body[key].(bool)
	return b
}

func errResult(status int, errType, msg string) runResult {
	return runResult{
		Status: status,
		Body:   map[string]any{"error": map[string]any{"message": msg, "type": errType}},
	}
}

// errResultWithDetails 在错误体上附加结构化 details（error.details）。
// 仅用于 no_available_account 这类「成因需要程序化判读」的出口；message 仍是
// 完整可读文案，details 只是同一信息的机器可读形态，不携带账号名等敏感信息。
func errResultWithDetails(status int, errType, msg string, details map[string]any) runResult {
	return runResult{
		Status: status,
		Body: map[string]any{"error": map[string]any{
			"message": msg,
			"type":    errType,
			"details": details,
		}},
	}
}

// requestDeadlineResult 请求级墙钟预算用尽时的终态。
//
// 与 no_available_account 刻意分开：池子里可能仍有可用账号，失败原因是「等太久」
// 而不是「没号」。客户端据此可以选择重试，而不用去后台查账号状态。
func requestDeadlineResult(attempts int) runResult {
	return errResultWithDetails(http.StatusServiceUnavailable, "request_deadline_exceeded",
		fmt.Sprintf("请求总耗时超过 %s，已停止换号（已尝试 %d 个账号）", config.RequestDeadline, attempts),
		map[string]any{
			"attempts":         attempts,
			"deadline_seconds": int(config.RequestDeadline.Seconds()),
		})
}

// passthroughBodyWithType 解析上游错误体透传；解析失败时构造兜底错误结构。
func passthroughBodyWithType(text, fallbackType string) any {
	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err == nil {
		return payload
	}
	return map[string]any{"error": map[string]any{
		"message": textPreview(text),
		"type":    fallbackType,
	}}
}

// MessageFromJSON 取业务错误的 msg/message 字段，回退到正文预览。
// 导出给 asyncpool 复用：两条路径对同一份上游错误体必须给出同样的文案。
func MessageFromJSON(text string, raw []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err == nil {
		for _, key := range []string{"msg", "message"} {
			if s, ok := payload[key].(string); ok && s != "" {
				return s
			}
		}
	}
	return textPreview(text)
}

func textPreview(text string) string {
	if len(text) > 500 {
		return text[:500]
	}
	return text
}

func hasCaptchaChallengeHeader(header http.Header) bool {
	for _, name := range captchaHeaders {
		if header.Get(name) != "" {
			return true
		}
	}
	return false
}

func orCurrent(modelName string) string {
	if modelName == "" {
		return "當前模型"
	}
	return modelName
}

func orDash(modelName string) string {
	if modelName == "" {
		return "-"
	}
	return modelName
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = cryptoRand.Read(b)
	return fmt.Sprintf("%x", b)
}
