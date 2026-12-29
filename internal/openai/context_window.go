// 上下文窗口耗尽的统一判定与错误形态。
//
// 上游可能用 HTTP 400 + error.code 表达（既有路径按原 JSON 透传），也可能在成功响应
// 或流结束时返回 stop_reason=model_context_window_exceeded。Chat/Responses 两种 OpenAI
// 形态没有对应的 finish_reason/incomplete 原因，旧实现会把它误报成 stop/completed，
// 客户端因此不会压缩会话后重试。本文件只做「明确信号」的搬运，不做自动摘要或重放。
package openai

import (
	"net/http"
	"strings"

	"zcode2api/internal/gateway"
)

// contextWindowStopReasons 上游以结束原因表达上下文窗口耗尽的取值。
// 与 ZCode 客户端 createEmptyContextExceededError 的错误码集合对齐（该集合还含
// context_exceeded 等 HTTP 错误码；这里只收可能出现在 stop_reason 中的值）。
var contextWindowStopReasons = map[string]bool{
	"model_context_window_exceeded": true,
	"context_window_exceeded":       true,
	"model_context_exceeded":        true,
	"context_length_exceeded":       true,
	"prompt_too_long":               true,
}

// isContextWindowStopReason 判断 stop_reason 是否明确表示上下文窗口耗尽。
func isContextWindowStopReason(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	return contextWindowStopReasons[strings.ToLower(strings.TrimSpace(s))]
}

// contextWindowExceededMessage 给调用方的可读说明。
func contextWindowExceededMessage() string {
	return "模型上下文窗口已超出（上游以 model_context_window_exceeded 结束）：请压缩会话或减少历史后重试"
}

// messageHasContent 判断非流式 Anthropic 响应是否已有实质输出。
// 仅含推理元数据（thinking 文本为空）或空 content 视为空结果；这类空结果配合
// 上下文超限结束原因时返回 400，让客户端走压缩恢复。
func messageHasContent(payload map[string]any) bool {
	switch c := payload["content"].(type) {
	case string:
		return strings.TrimSpace(c) != ""
	case []any:
		for _, raw := range c {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch block["type"] {
			case "text":
				if s, _ := block["text"].(string); strings.TrimSpace(s) != "" {
					return true
				}
			case "thinking":
				if s, _ := block["thinking"].(string); strings.TrimSpace(s) != "" {
					return true
				}
			case "tool_use":
				return true
			}
		}
	}
	return false
}

// writeContextWindowExceeded 以 400 + context_length_exceeded 回复非流式空结果。
func writeContextWindowExceeded(w http.ResponseWriter) {
	gateway.WriteJSON(w, http.StatusBadRequest, map[string]any{
		"error": map[string]any{
			"message": contextWindowExceededMessage(),
			"type":    "invalid_request_error",
			"code":    "context_length_exceeded",
		},
	})
}
