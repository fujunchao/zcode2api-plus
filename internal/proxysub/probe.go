package proxysub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"

	"zcode2api/internal/config"
	"zcode2api/internal/proxy"
)

// probeTimeout 单条代理探针的整体超时（context 与响应头超时共用同一值）。
//
// 2026-12-12 对同一批 46 条候选线路实测：6s 只有 17 条可达，10s 有 27 条可达，
// 说明 6s 会把「慢但可用」的线路判死。下游订阅任务 budget_seconds=180、
// concurrency=4、candidates=15，按 10s 算最坏 15/4*10=37.5s，预算放得下。
const probeTimeout = 10 * time.Second

// 订阅拉取（不是代理探针）的超时与重试次数。
//
// 2026-12-28 生产统计：自动订阅任务约 16% 的失败是「订阅连接失败或超时」，
// 且失败耗时几乎都贴在旧的 10s 上限上——上游 proxy-checker 的快照 JSON 已是 1MB 量级，
// 跨境 RTT 加抖动经常把总耗时顶过 10s，线路本身往往没问题。
// 因此单次超时放宽到 30s，并在**网络层失败**时重试一次；确定性结论（地址非法、
// 非 200、超大小限制）不重试，重试只会白等一轮任务预算。
//
// 预算核算（budget_seconds 默认 180、concurrency=4、candidates=15）：
// 拉取最多 30s×2 + 退避 0.5s ≈ 60.5s，探针 15/4×10s ≈ 37.5s，合计 < 180s。
const (
	fetchTimeout  = 30 * time.Second
	fetchAttempts = 2
)

// 订阅响应读取的两类失败：前者是网络层中断（值得重试），后者是确定性越界。
var (
	errReadFailed = errors.New("响应读取失败")
	errTooLarge   = errors.New("响应超过大小限制")
)

func readLimited(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, errReadFailed
	}
	if int64(len(data)) > limit {
		return nil, errTooLarge
	}
	return data, nil
}

func noRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

// fetchError 区分「值得重试的网络层失败」与「确定性结论」（地址非法、非 200、超大小）。
// 只重试前者：后者重试只会白等一轮任务预算，还会把错误文案改得难排查。
type fetchError struct {
	msg   string
	retry bool
}

func (e *fetchError) Error() string { return e.msg }

// fetch 拉取订阅正文；网络层失败时按 fetchAttempts 重试，其余错误立即返回。
//
// 上游 proxy-checker 的订阅快照本身是稳定文件，偶发失败几乎都是跨境抖动/网关切换，
// 隔一次就能通过；因此重试次数固定为 1，不做指数退避（那会吃掉探针预算）。
func fetch(ctx context.Context, endpoint string) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		data, err := fetchOnce(ctx, endpoint)
		if err == nil {
			return data, nil
		}
		var fe *fetchError
		if !errors.As(err, &fe) || !fe.retry || attempt >= fetchAttempts || ctx.Err() != nil {
			return nil, err
		}
		// 重试前短暂让路：上游重启/网关切换这类抖动用「立刻再打一次」救不回来。
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func fetchOnce(ctx context.Context, endpoint string) ([]byte, error) {
	transport, err := proxy.NewTransport("", fetchTimeout)
	if err != nil {
		return nil, &fetchError{msg: "订阅客户端构造失败"}
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: fetchTimeout, CheckRedirect: noRedirect}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &fetchError{msg: "订阅地址无效"}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, &fetchError{msg: "订阅连接失败或超时", retry: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &fetchError{msg: "订阅未返回 HTTP 200，请检查地址与访问权限"}
	}
	data, err := readLimited(resp.Body, MaxResponse)
	if err != nil {
		// 读到一半断开/连接被重置属于网络层失败；超过大小限制是确定性结论。
		return nil, &fetchError{msg: err.Error(), retry: errors.Is(err, errReadFailed)}
	}
	return data, nil
}

// Parse 保留逐条拒绝计数，但结构/大小越界拒绝整批，绝不退回 TXT 导入。
func Parse(data []byte, _ Config, now time.Time) ([]Candidate, Run, error) {
	report := Run{}
	if len(data) > MaxResponse {
		return nil, report, errors.New("订阅超过大小限制")
	}
	var rows []json.RawMessage
	if !strings.HasPrefix(strings.TrimSpace(string(data)), "[") || json.Unmarshal(data, &rows) != nil {
		return nil, report, errors.New("订阅必须是完整 JSON 数组")
	}
	if len(rows) > MaxItems {
		return nil, report, errors.New("订阅条目超过 1000 条")
	}
	report.Received = len(rows)
	out := []Candidate{}
	seen := map[string]bool{}
	for _, row := range rows {
		var item struct {
			Proxy    string          `json:"proxy"`
			Target   string          `json:"target_profile"`
			Usable   bool            `json:"usable"`
			Aux      map[string]bool `json:"aux_reachable"`
			Streak   json.RawMessage `json:"pass_streak"`
			Failures int             `json:"fail_count"`
			LastOK   json.RawMessage `json:"last_ok"`
			IP       string          `json:"ip"`
			Shared   bool            `json:"ip_shared"`
			Latency  float64         `json:"latency"`
		}
		if json.Unmarshal(row, &item) != nil || item.Target != "zai" || !item.Usable || !item.Aux["zcode"] || item.Failures != 0 {
			report.Rejected++
			continue
		}
		endpoint, err := PublicEndpoint(item.Proxy)
		if err != nil {
			report.Rejected++
			continue
		}
		key := Fingerprint(endpoint)
		if seen[key] {
			report.Existing++
			continue
		}
		seen[key] = true
		ip := ""
		if parsed, err := netip.ParseAddr(item.IP); err == nil {
			ip = parsed.Unmap().String()
		}
		// 外部历史只影响排序：缺失、异常或旧记录不能阻止当次本机复检。
		lastOK := historyNumber(item.LastOK)
		if lastOK < 946684800000 || lastOK > now.Add(5*time.Minute).UnixMilli() {
			// 秒单位/明显异常/未来时间降为未知，不猜测转换，也不给排序优势。
			lastOK = 0
		}
		out = append(out, Candidate{URL: endpoint, Key: key, LastOK: lastOK, Streak: int(historyNumber(item.Streak)), IP: ip, Shared: item.Shared, Latency: int64(item.Latency)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].LastOK != out[j].LastOK {
			return out[i].LastOK > out[j].LastOK
		}
		if out[i].Streak != out[j].Streak {
			return out[i].Streak > out[j].Streak
		}
		if out[i].Latency != out[j].Latency {
			return out[i].Latency > 0 && (out[j].Latency <= 0 || out[i].Latency < out[j].Latency)
		}
		return out[i].Key < out[j].Key
	})
	return out, report, nil
}

func historyNumber(raw json.RawMessage) int64 {
	var value int64
	if json.Unmarshal(raw, &value) != nil || value < 0 {
		return 0
	}
	return value
}

func TargetSupported() bool {
	u, err := url.Parse(config.UpstreamZai)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "zcode.z.ai") && (u.Port() == "" || u.Port() == "443") && u.User == nil
}

func probe(ctx context.Context, candidate Candidate) Detail {
	start := time.Now()
	result := Detail{Key: candidate.Key, Endpoint: candidate.URL}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	transport, err := proxy.NewTransport(candidate.URL, probeTimeout)
	if err != nil {
		result.Reason = "代理传输构造失败"
		return result
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: noRedirect}
	result.OK, result.Reason = probeConfig(ctx, client, ProbeTarget)
	result.MS = time.Since(start).Milliseconds()
	return result
}

// 单独保留实际 HTTP 接缝，测试用本地 TLS/代理链路，不替换响应判定。
func probeConfig(ctx context.Context, client *http.Client, target string) (bool, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false, "探针地址无效"
	}
	req.Header.Set("User-Agent", config.UserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false, "探针连接失败或超时"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, "配置入口未返回 HTTP 200"
	}
	data, err := readLimited(resp.Body, 64<<10)
	if err != nil {
		return false, err.Error()
	}
	// 两种 providers 形态并存，用 json.RawMessage 保留原始内容，避免强类型把
	// 「缺失」「null」「空数组」混成同一个零值：
	//   - 旧形态（≤2.15.2）：data.providers = [{"id":"bigmodel"}]
	//   - 新形态（上游 2026-12-11 起）：data.configs.providers = ["bigmodel","z-ai"]
	var payload struct {
		Code *int `json:"code"`
		Data struct {
			Providers json.RawMessage `json:"providers"`
			Configs   struct {
				Providers json.RawMessage `json:"providers"`
			} `json:"configs"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &payload) != nil || payload.Code == nil || *payload.Code != 0 {
		return false, "配置响应不符合契约"
	}
	// 新形态优先；旧形态保留为兼容回退，两者都空才算缺少 providers。
	if hasProvider(payload.Data.Configs.Providers) || hasProvider(payload.Data.Providers) {
		return true, "配置入口复检通过，未验证模型业务"
	}
	return false, "配置响应缺少 providers"
}

// hasProvider 判断 providers 字段里是否至少有一个有效 provider。
// 新形态是字符串数组（["bigmodel","z-ai"]），旧形态是对象数组（[{"id":"bigmodel"}]），
// 两种元素形态都认；字段缺失、null、空数组、全空白元素一律视为没有。
func hasProvider(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var names []string
	if json.Unmarshal(raw, &names) == nil {
		for _, name := range names {
			if strings.TrimSpace(name) != "" {
				return true
			}
		}
		return false
	}
	var items []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	for _, item := range items {
		if strings.TrimSpace(item.ID) != "" {
			return true
		}
	}
	return false
}
