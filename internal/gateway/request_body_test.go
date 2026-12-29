package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zcode2api/internal/auth"
)

// 请求体超过 http.MaxBytesReader 上限时必须返回 413 request_too_large，
// 而不是误导性的 400「请求体不是合法 JSON」；且不得触达上游。
func TestMessagesBodyTooLargeReturns413(t *testing.T) {
	f := newFixture(t)
	h := &Handler{Engine: f.eng, Auth: auth.New(f.st)}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("x-api-key", "sk-test")
	rec := httptest.NewRecorder()
	req.Body = http.MaxBytesReader(rec, io.NopCloser(strings.NewReader(`{"model":"GLM-5.4","max_tokens":8,"messages":[]}`)), 8)
	h.handleMessages(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超限应返回 413，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"type":"request_too_large"`) || !strings.Contains(rec.Body.String(), `"code":"request_too_large"`) {
		t.Fatalf("413 错误体应含 request_too_large: %s", rec.Body.String())
	}
	if f.callCount() != 0 {
		t.Fatalf("请求体超限不得触达上游: %d", f.callCount())
	}
}

// 畸形 JSON 仍是 400，不能被超限分支吞掉。
func TestMessagesMalformedJSONStill400(t *testing.T) {
	f := newFixture(t)
	h := &Handler{Engine: f.eng, Auth: auth.New(f.st)}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":`))
	req.Header.Set("x-api-key", "sk-test")
	rec := httptest.NewRecorder()
	h.handleMessages(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "合法 JSON") {
		t.Fatalf("畸形 JSON 应返回 400: %d %s", rec.Code, rec.Body.String())
	}
}

func TestIsBodyTooLarge(t *testing.T) {
	if !IsBodyTooLarge(&http.MaxBytesError{Limit: 1}) || IsBodyTooLarge(errors.New("syntax error")) {
		t.Fatal("IsBodyTooLarge 只应识别 *http.MaxBytesError")
	}
}
