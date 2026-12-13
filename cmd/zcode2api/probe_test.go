package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zcode2api/internal/model"
)

func probeMessageBody(extra string) []byte {
	return []byte(`{"type":"message","role":"assistant","id":"msg_probe","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"` + extra + `}`)
}

type probeFailingReader struct {
	data []byte
	err  error
}

func (r *probeFailingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestReadProbeResponseKeepsCompleteBodyAndSeparatePreview(t *testing.T) {
	raw := append(probeMessageBody(``), bytes.Repeat([]byte("x"), probeResponsePreviewLimit+128)...)
	got, err := readProbeResponse(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("合法的超过预览上限响应不应失败: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("响应校验应保留完整正文: got=%d want=%d", len(got), len(raw))
	}
	prefix := probeBodyPrefix(got)
	if len(prefix) != probeResponsePreviewLimit {
		t.Fatalf("诊断预览应独立限制为 %d 字节，实际 %d", probeResponsePreviewLimit, len(prefix))
	}
	if !strings.HasPrefix(prefix, `{"type":"message"`) {
		t.Fatalf("诊断预览不是响应开头: %q", prefix[:min(32, len(prefix))])
	}
}

func TestReadProbeResponseLimitsAndPropagatesReadErrors(t *testing.T) {
	if _, err := readProbeResponse(bytes.NewReader(bytes.Repeat([]byte("a"), probeResponseLimit))); err != nil {
		t.Fatalf("恰好达到响应上限不应失败: %v", err)
	}
	tooLarge, err := readProbeResponse(bytes.NewReader(bytes.Repeat([]byte("a"), probeResponseLimit+1)))
	if err == nil || len(tooLarge) != probeResponseLimit+1 {
		t.Fatalf("超限响应必须明确失败且最多保留上限+1字节: len=%d err=%v", len(tooLarge), err)
	}
	wantErr := errors.New("synthetic read failure")
	partial, err := readProbeResponse(&probeFailingReader{data: []byte("partial"), err: wantErr})
	if err == nil || string(partial) != "partial" {
		t.Fatalf("读取错误必须保留诊断片段并向上返回: body=%q err=%v", partial, err)
	}
}

func TestValidateProbeResponseRequiresCompleteAssistantAnswer(t *testing.T) {
	cases := []struct {
		name string
		code int
		body []byte
		want string
	}{
		{name: "valid", code: http.StatusOK, body: probeMessageBody(``), want: ""},
		{name: "business_zero_is_not_failure", code: http.StatusOK, body: probeMessageBody(`,"code":0`), want: ""},
		{name: "business_error", code: http.StatusOK, body: []byte(`{"code":3012,"message":"rejected"}`), want: "业务错误"},
		{name: "error_object_without_code", code: http.StatusOK, body: []byte(`{"error":{"type":"upstream_error","message":"failed"}}`), want: "error"},
		{name: "empty_body", code: http.StatusOK, body: nil, want: "JSON"},
		{name: "html", code: http.StatusOK, body: []byte(`<html>bad</html>`), want: "JSON"},
		{name: "truncated_json", code: http.StatusOK, body: []byte(`{"type":"message","role":"assistant"`), want: "JSON"},
		{name: "trailing_json", code: http.StatusOK, body: append(probeMessageBody(``), []byte(` {"extra":true}`)...), want: "单个"},
		{name: "redirect", code: http.StatusFound, body: probeMessageBody(``), want: "HTTP 200"},
		{name: "server_error", code: http.StatusBadGateway, body: probeMessageBody(``), want: "HTTP 200"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProbeResponse(tc.code, tc.body)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("应通过响应校验: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("应因 %q 失败，实际 %v", tc.want, err)
			}
		})
	}
}

func TestValidateDefaultProbeAnswerRequiresVisibleTextAndNaturalEnd(t *testing.T) {
	cases := []struct {
		name string
		body []byte
		want string
	}{
		{name: "valid", body: probeMessageBody(``), want: ""},
		{name: "thinking_only", body: []byte(`{"type":"message","role":"assistant","id":"msg_probe","content":[{"type":"thinking","thinking":"合成内容"}],"stop_reason":"end_turn"}`), want: "非空文本"},
		{name: "empty_text", body: []byte(`{"type":"message","role":"assistant","id":"msg_probe","content":[{"type":"text","text":"  "}],"stop_reason":"end_turn"}`), want: "非空文本"},
		{name: "output_limit", body: []byte(`{"type":"message","role":"assistant","id":"msg_probe","content":[{"type":"text","text":"合成回答"}],"stop_reason":"max_tokens"}`), want: "end_turn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDefaultProbeAnswer(tc.body)
			if tc.want == "" && err != nil {
				t.Fatalf("正常回答被拒绝: %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("应因 %q 失败，实际 %v", tc.want, err)
			}
		})
	}
}

func TestProbeBusinessCodeOutputRejectsUntrustedStrings(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"0", "0"}, {"3012", "3012"}, {"", ""}, {"secret", ""}, {"12345678901", ""},
	} {
		if got := safeProbeBusinessCode(tc.input); got != tc.want {
			t.Errorf("safeProbeBusinessCode(%q)=%q, 期望 %q", tc.input, got, tc.want)
		}
	}
}

func TestProbeTransportRejectsInvalidProxyWithoutDirectFallback(t *testing.T) {
	badProxy := "not-a-proxy"
	transport, egress, err := probeTransport(&model.Account{ProxyURL: &badProxy}, time.Second)
	if err == nil || transport != nil || egress != "account_proxy" {
		t.Fatalf("无效账号代理必须停止探针而非悄悄直连: transport=%v egress=%q err=%v", transport, egress, err)
	}
}

func TestProbeHTTPClientDoesNotFollowRedirect(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/final", http.StatusFound)
	}))
	defer srv.Close()

	client := newProbeHTTPClient(http.DefaultTransport, time.Second)
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound || calls.Load() != 1 {
		t.Fatalf("探针遇到重定向必须停止，status=%d calls=%d", resp.StatusCode, calls.Load())
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}
