package openai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zcode2api/internal/gateway"
)

func TestContextWindowStopReasonMapping(t *testing.T) {
	for _, reason := range []string{"model_context_window_exceeded", "context_window_exceeded", "model_context_exceeded", "context_length_exceeded", "prompt_too_long"} {
		if got := mapStopReason(reason); got != "length" {
			t.Fatalf("mapStopReason(%q) = %q, want length", reason, got)
		}
		status, details := responsesCompletion(reason)
		if status != "incomplete" {
			t.Fatalf("responsesCompletion(%q) = %q, want incomplete", reason, status)
		}
		if d, _ := details.(map[string]any); d["reason"] != "model_context_window_exceeded" {
			t.Fatalf("incomplete_details 不符: %v", details)
		}
	}
	// 普通 max_tokens 仍是输出预算截断，不能被当成上下文窗口。
	if status, details := responsesCompletion("max_tokens"); status != "incomplete" || details.(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("max_tokens 映射不应改变: %v %v", status, details)
	}

	empty := map[string]any{"content": []any{map[string]any{"type": "thinking", "thinking": ""}}}
	if messageHasContent(empty) {
		t.Fatal("只有空 thinking 元数据应视为空结果")
	}
	if !messageHasContent(map[string]any{"content": []any{map[string]any{"type": "thinking", "thinking": "想了想"}}}) {
		t.Fatal("非空推理文本应视为有内容")
	}
	if !messageHasContent(map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "c1"}}}) {
		t.Fatal("工具调用应视为有内容")
	}
}

func TestChatStreamContextWindowEmptyBecomesError(t *testing.T) {
	upstream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","model":"GLM-5.4","usage":{"input_tokens":5}}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"model_context_window_exceeded"},"usage":{"output_tokens":0}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	var out strings.Builder
	if err := reencodeSSE(strings.NewReader(upstream), false, func(s string) error { out.WriteString(s); return nil }); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, `"code":"context_length_exceeded"`) || !strings.Contains(got, `"error"`) {
		t.Fatalf("空结果应返回 context_length_exceeded 错误 chunk: %s", got)
	}
	if strings.Contains(got, `"finish_reason":"stop"`) || strings.Contains(got, "[DONE]") {
		t.Fatalf("不能把空结果伪装成正常结束: %s", got)
	}
}

func TestChatStreamContextWindowWithContentUsesLength(t *testing.T) {
	upstream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","model":"GLM-5.4","usage":{"input_tokens":5}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"model_context_window_exceeded"},"usage":{"output_tokens":1}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	var out strings.Builder
	if err := reencodeSSE(strings.NewReader(upstream), false, func(s string) error { out.WriteString(s); return nil }); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, `"content":"partial"`) {
		t.Fatalf("已输出正文应保留: %s", got)
	}
	if !strings.Contains(got, `"finish_reason":"length"`) {
		t.Fatalf("已有内容时应以 finish_reason=length 收尾: %s", got)
	}
	if strings.Contains(got, `"code":"context_length_exceeded"`) || !strings.Contains(got, "[DONE]") {
		t.Fatalf("已有内容不应再发空结果错误: %s", got)
	}
}

func TestResponsesStreamContextWindowEmptyBecomesFailed(t *testing.T) {
	upstream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","model":"GLM-5.4","usage":{"input_tokens":5}}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"model_context_window_exceeded"},"usage":{"output_tokens":0}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	var events []string
	if err := reencodeResponsesSSE(strings.NewReader(upstream), func(ev string) error { events = append(events, ev); return nil }, true); err != nil {
		t.Fatal(err)
	}
	var failed map[string]any
	for _, ev := range events {
		if strings.Contains(ev, "event: response.failed") {
			data := strings.TrimPrefix(strings.SplitN(ev, "\n", 2)[1], "data: ")
			if err := json.Unmarshal([]byte(data), &failed); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Contains(ev, "event: response.completed") {
			t.Fatalf("空结果不能发 response.completed: %s", ev)
		}
	}
	if failed == nil {
		t.Fatalf("空结果应发 response.failed: %v", events)
	}
	resp, _ := failed["response"].(map[string]any)
	errObj, _ := resp["error"].(map[string]any)
	if resp["status"] != "failed" || errObj["code"] != "context_length_exceeded" {
		t.Fatalf("response.failed 错误码不符: %v", resp)
	}
}

func TestResponsesStreamContextWindowWithContentIsIncomplete(t *testing.T) {
	upstream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","model":"GLM-5.4","usage":{"input_tokens":5}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"model_context_window_exceeded"},"usage":{"output_tokens":1}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	var events []string
	if err := reencodeResponsesSSE(strings.NewReader(upstream), func(ev string) error { events = append(events, ev); return nil }, true); err != nil {
		t.Fatal(err)
	}
	var final map[string]any
	for _, ev := range events {
		if strings.Contains(ev, "event: response.incomplete") {
			data := strings.TrimPrefix(strings.SplitN(ev, "\n", 2)[1], "data: ")
			if err := json.Unmarshal([]byte(data), &final); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Contains(ev, "event: response.completed") {
			t.Fatalf("窗口耗尽不能发 response.completed: %s", ev)
		}
	}
	if final == nil {
		t.Fatalf("已有内容应发 response.incomplete: %v", events)
	}
	resp, _ := final["response"].(map[string]any)
	details, _ := resp["incomplete_details"].(map[string]any)
	if resp["status"] != "incomplete" || details["reason"] != "model_context_window_exceeded" {
		t.Fatalf("incomplete_details 不符: %v", resp)
	}
}

func TestChatNonStreamContextWindow(t *testing.T) {
	empty := `{"id":"m1","model":"GLM-5.4","content":[],"stop_reason":"model_context_window_exceeded"}`
	rec := httptest.NewRecorder()
	if err := deliverJSON(rec, gateway.Delivery{Body: strings.NewReader(empty)}); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"context_length_exceeded"`) {
		t.Fatalf("空结果应 400 context_length_exceeded: %d %s", rec.Code, rec.Body.String())
	}

	withContent := `{"id":"m1","model":"GLM-5.4","content":[{"type":"text","text":"partial"}],"stop_reason":"model_context_window_exceeded"}`
	rec = httptest.NewRecorder()
	if err := deliverJSON(rec, gateway.Delivery{Body: strings.NewReader(withContent)}); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"finish_reason":"length"`) {
		t.Fatalf("已有内容应 200 且 finish_reason=length: %d %s", rec.Code, rec.Body.String())
	}
}

func TestResponsesNonStreamContextWindow(t *testing.T) {
	empty := `{"id":"m1","model":"GLM-5.4","content":[],"stop_reason":"model_context_window_exceeded"}`
	rec := httptest.NewRecorder()
	if err := deliverResponsesJSON(rec, gateway.Delivery{Body: strings.NewReader(empty)}, true); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"context_length_exceeded"`) {
		t.Fatalf("空结果应 400 context_length_exceeded: %d %s", rec.Code, rec.Body.String())
	}

	withContent := `{"id":"m1","model":"GLM-5.4","content":[{"type":"text","text":"partial"}],"stop_reason":"model_context_window_exceeded"}`
	rec = httptest.NewRecorder()
	if err := deliverResponsesJSON(rec, gateway.Delivery{Body: strings.NewReader(withContent)}, true); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"incomplete"`) || !strings.Contains(rec.Body.String(), `"reason":"model_context_window_exceeded"`) {
		t.Fatalf("已有内容应 200 且 incomplete/model_context_window_exceeded: %d %s", rec.Code, rec.Body.String())
	}
}

// 上游 HTTP 400 已带结构化 context 错误码时，OpenAI 兼容层应原样保留，不能被改写成其他类型。
func TestChatUpstreamContextErrorCodePreserved(t *testing.T) {
	f := newFixture(t)
	f.setResponder(func(int) (int, string, string) {
		return http.StatusBadRequest, "application/json", `{"error":{"type":"invalid_request_error","message":"context too long","code":"context_length_exceeded"}}`
	})
	status, body := f.postChat(t, "sk-test", `{"model":"GLM-5.4","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "context_length_exceeded") {
		t.Fatalf("上游 400 的 context 错误码应保留: %d %s", status, body)
	}
}
