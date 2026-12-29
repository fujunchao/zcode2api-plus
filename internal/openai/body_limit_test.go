package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zcode2api/internal/auth"
)

// /v1/chat/completions 与 /v1/responses 的请求体超限都返回 413，不得触达上游。
func TestOpenAIBodyTooLargeReturns413(t *testing.T) {
	f := newFixture(t)
	h := New(f.eng, auth.New(f.st))
	cases := []struct {
		name   string
		path   string
		handle func(http.ResponseWriter, *http.Request)
	}{
		{"chat", "/v1/chat/completions", h.handleChatCompletions},
		{"responses", "/v1/responses", h.handleResponses},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			req.Header.Set("Authorization", "Bearer sk-test")
			rec := httptest.NewRecorder()
			req.Body = http.MaxBytesReader(rec, io.NopCloser(strings.NewReader(`{"model":"GLM-5.4","messages":[]}`)), 8)
			tc.handle(rec, req)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("超限应返回 413，实际 %d: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"code":"request_too_large"`) {
				t.Fatalf("413 错误体缺少 request_too_large: %s", rec.Body.String())
			}
		})
	}
	if n := func() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }(); n != 0 {
		t.Fatalf("请求体超限不得触达上游: %d", n)
	}
}
