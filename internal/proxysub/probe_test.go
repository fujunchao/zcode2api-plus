package proxysub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fixture(raw string, now time.Time) map[string]any {
	return map[string]any{"proxy": raw, "target_profile": "zai", "usable": true, "aux_reachable": map[string]bool{"zcode": true}, "pass_streak": 2, "last_ok": now.UnixMilli()}
}

func TestSubscriptionContract(t *testing.T) {
	now := time.Unix(1791892313, 0)
	for _, tc := range []struct {
		name              string
		patch             func(map[string]any)
		accepted, expired int
	}{
		{"有效", func(map[string]any) {}, 1, 0},
		{"不同档位", func(x map[string]any) { x["target_profile"] = "generic" }, 0, 0},
		{"错误布尔", func(x map[string]any) { x["usable"] = "true" }, 0, 0},
		{"未达标", func(x map[string]any) { x["aux_reachable"] = map[string]bool{"zcode": false} }, 0, 0},
		{"一次成功", func(x map[string]any) { x["pass_streak"] = 1 }, 1, 0},
		{"失败记录", func(x map[string]any) { x["fail_count"] = 1 }, 0, 0},
		{"秒时间戳", func(x map[string]any) { x["last_ok"] = now.Unix() }, 1, 0},
		{"过期", func(x map[string]any) { x["last_ok"] = now.Add(-3 * time.Hour).UnixMilli() }, 1, 0},
		{"未来", func(x map[string]any) { x["last_ok"] = now.Add(6 * time.Minute).UnixMilli() }, 1, 0},
		{"缺时间", func(x map[string]any) { delete(x, "last_ok") }, 1, 0},
		{"未知字段", func(x map[string]any) { x["future_field"] = true }, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := fixture("http://8.8.8.8:8080", now)
			tc.patch(item)
			data, _ := json.Marshal([]any{item})
			got, report, err := Parse(data, DefaultConfig(), now)
			if err != nil || len(got) != tc.accepted || report.Expired != tc.expired {
				t.Fatalf("got=%v report=%+v err=%v", got, report, err)
			}
		})
	}
	for _, raw := range []string{`null`, `{}`, `[{}`, `[] []`, `<html>login</html>`, strings.Repeat(" ", MaxResponse+1), "[" + strings.Repeat("{},", MaxItems) + "{}]"} {
		if _, _, err := Parse([]byte(raw), DefaultConfig(), now); err == nil {
			t.Fatalf("应拒绝异常订阅，长度=%d", len(raw))
		}
	}
	items := []any{fixture("HTTP://8.8.8.8:08080/", now), fixture("http://8.8.8.8:8080", now), fixture("socks5://8.8.8.8:8080", now), fixture("socks5h://8.8.8.8:8080", now)}
	raw, _ := json.Marshal(items)
	got, report, err := Parse(raw, DefaultConfig(), now)
	if err != nil || len(got) != 3 || report.Existing != 1 {
		t.Fatalf("去重不能合并不同协议: %v %+v %v", got, report, err)
	}
}

func TestSubscriptionPublicEndpoints(t *testing.T) {
	for _, raw := range []string{"http://127.0.0.1:80", "http://10.0.0.1:80", "http://169.254.169.254:80", "http://100.64.0.1:80", "http://192.0.2.1:80",
		"http://224.1.1.1:80", "http://[::ffff:127.0.0.1]:80", "http://[::1]:80", "http://[fc00::1]:80", "http://[2001:db8::1]:80", "http://[2002:0808:0808::1]:80",
		"http://example.com:80", "http://user:secret@8.8.8.8:80", "http://8.8.8.8:80/path", "http://8.8.8.8:80?a=b", "http://8.8.8.8:80#fragment", "http://8.8.8.8:0", "ftp://8.8.8.8:80"} {
		if _, err := PublicEndpoint(raw); err == nil {
			t.Fatalf("应拒绝 %s", raw)
		}
	}
	for _, raw := range []string{"http://8.8.8.8:80", "https://1.1.1.1:443", "socks5h://[2606:4700:4700::1111]:1080"} {
		if _, err := PublicEndpoint(raw); err != nil {
			t.Fatalf("合法地址 %s: %v", raw, err)
		}
	}
}

func TestSubscriptionConfigProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		// 旧形态（data.providers 对象数组）必须继续成立。
		{"旧形态-providers 对象数组", 200, `{"code":0,"data":{"providers":[{"id":"bigmodel"}]}}`, true},
		{"旧形态-缺 code", 200, `{"data":{"providers":[{"id":"bigmodel"}]}}`, false},
		{"旧形态-空数组", 200, `{"code":0,"data":{"providers":[]}}`, false},
		{"旧形态-空 id", 200, `{"code":0,"data":{"providers":[{"id":""}]}}`, false},
		// 新形态（data.configs.providers 字符串数组），2026-12-11 起上游的真实返回。
		{"新形态-configs 字符串数组", 200, `{"code":0,"msg":"","data":{"configs":{"providers":["bigmodel","z-ai"]}}}`, true},
		{"新形态-与旧字段同时存在", 200, `{"code":0,"data":{"configs":{"providers":["bigmodel","z-ai"]},"providers":[{"id":"legacy"}]}}`, true},
		{"新形态-全空白字符串", 200, `{"code":0,"data":{"configs":{"providers":["","  "]}}}`, false},
		{"新形态-code 非 0", 200, `{"code":3012,"data":{"configs":{"providers":["bigmodel"]}}}`, false},
		// 回退：configs 侧没有有效 provider 时仍认旧字段。
		{"回退-configs 空数组-旧字段有值", 200, `{"code":0,"data":{"configs":{"providers":[]},"providers":[{"id":"legacy"}]}}`, true},
		{"回退-configs 缺 providers-旧字段有值", 200, `{"code":0,"data":{"configs":{"theme":"dark"},"providers":[{"id":"legacy"}]}}`, true},
		{"两者都空", 200, `{"code":0,"data":{"configs":{"providers":[]},"providers":[]}}`, false},
		{"configs 缺 providers", 200, `{"code":0,"data":{"configs":{"theme":"dark"}}}`, false},
		{"configs-providers 为 null", 200, `{"code":0,"data":{"configs":{"providers":null}}}`, false},
		// 结构性拒绝与旧的边界用例。
		{"非 JSON", 200, `<html>providers</html>`, false},
		{"405", 405, `{"code":3012,"msg":"unusual activity"}`, false},
		{"401", 401, `{"code":0}`, false},
		{"500", 500, `{"code":0,"data":{"providers":[{"id":"bigmodel"}]}}`, false},
		{"超长响应", 200, strings.Repeat("x", 65537), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" || r.Method != "GET" {
					t.Error("探测不应携带凭据")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			ok, reason := probeConfig(context.Background(), server.Client(), server.URL)
			if ok != tc.ok {
				t.Fatalf("ok=%v reason=%s", ok, reason)
			}
			// 系统信任链不认识测试证书，不能为探测绕过 TLS 校验。
			if tc.ok {
				if ok, _ := probeConfig(context.Background(), http.DefaultClient, server.URL); ok {
					t.Fatal("不受信证书被接受")
				}
			}
		})
	}
}

func TestSubscriptionFetchBoundsAndPrivacy(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetHits++; _, _ = w.Write([]byte("[]")) }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/secret":
			http.Redirect(w, r, target.URL, 302)
		case "/huge":
			_, _ = w.Write([]byte(strings.Repeat("x", MaxResponse+1)))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	}))
	defer server.Close()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	if data, err := fetch(context.Background(), server.URL); err != nil || string(data) != "[]" {
		t.Fatalf("显式直连: %s %v", data, err)
	}
	for _, path := range []string{"/secret", "/huge"} {
		_, err := fetch(context.Background(), server.URL+path+"?token=secret-value")
		if err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Fatal("应失败且不泄露 token")
		}
	}
	if targetHits != 0 {
		t.Fatal("不应跟随订阅重定向")
	}
}

func TestSubscriptionFetchRetry(t *testing.T) {
	// drop 直接断开 TCP，制造 client.Do 层面的网络错误（最贴近真实抖动）。
	drop := func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}

	t.Run("首次网络失败重试一次后成功", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				drop(w)
				return
			}
			_, _ = w.Write([]byte("[]"))
		}))
		defer server.Close()
		data, err := fetch(context.Background(), server.URL)
		if err != nil || string(data) != "[]" || hits.Load() != 2 {
			t.Fatalf("重试后应成功: data=%q err=%v hits=%d", data, err, hits.Load())
		}
	})

	t.Run("连续网络失败只重试一次", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			drop(w)
		}))
		defer server.Close()
		_, err := fetch(context.Background(), server.URL)
		if err == nil || !strings.Contains(err.Error(), "订阅连接失败或超时") || hits.Load() != int32(fetchAttempts) {
			t.Fatalf("应按 %d 次尝试后失败: err=%v hits=%d", fetchAttempts, err, hits.Load())
		}
	})

	t.Run("非 200 不重试", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		if _, err := fetch(context.Background(), server.URL); err == nil || hits.Load() != 1 {
			t.Fatalf("非 200 是确定性结论，不该重试: err=%v hits=%d", err, hits.Load())
		}
	})

	t.Run("超过大小限制不重试", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte(strings.Repeat("x", MaxResponse+1)))
		}))
		defer server.Close()
		if _, err := fetch(context.Background(), server.URL); err == nil || hits.Load() != 1 {
			t.Fatalf("超大小是确定性结论，不该重试: err=%v hits=%d", err, hits.Load())
		}
	})

	t.Run("上下文已取消立即返回且不发请求", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = w.Write([]byte("[]"))
		}))
		defer server.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := fetch(ctx, server.URL); err == nil || hits.Load() != 0 {
			t.Fatalf("已取消不应再发请求: err=%v hits=%d", err, hits.Load())
		}
	})
}

func TestSubscriptionFetchBudget(t *testing.T) {
	// 拉取超时与重试必须留在任务预算内，否则会挤掉候选探针（budget_seconds 默认 180）。
	const budget = 180 * time.Second
	if worst := fetchTimeout*time.Duration(fetchAttempts) + 40*time.Second; worst >= budget {
		t.Fatalf("订阅拉取最坏 %s 会挤占任务预算 %s", worst, budget)
	}
}
