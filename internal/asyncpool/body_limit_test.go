package asyncpool

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zcode2api/internal/config"
)

// /async/v1/messages 的请求体超限同样返回 413，而不是 400 或先建票。
func TestAsyncBodyTooLargeReturns413(t *testing.T) {
	p, st, _, _ := newTestPool(t)
	oldEnabled := config.AsyncEnabled
	config.AsyncEnabled = true
	t.Cleanup(func() { config.AsyncEnabled = oldEnabled })
	if err := st.SetSetting("gateway_key", "sk-test"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/async/v1/messages", nil)
	req.Header.Set("x-api-key", "sk-test")
	rec := httptest.NewRecorder()
	req.Body = http.MaxBytesReader(rec, io.NopCloser(strings.NewReader(`{"model":"GLM-5.4","messages":[]}`)), 8)
	p.handleAsyncMessages(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超限应返回 413，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"request_too_large"`) {
		t.Fatalf("413 错误体缺少 request_too_large: %s", rec.Body.String())
	}
}
