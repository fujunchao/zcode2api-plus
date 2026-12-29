// 请求体解码错误的统一处理：超限返回 413，畸形 JSON 由各入口保留原有 400。
package gateway

import (
	"errors"
	"fmt"
	"net/http"

	"zcode2api/internal/config"
)

// IsBodyTooLarge 判断请求体解码错误是否来自 http.MaxBytesReader 的大小上限。
//
// 四个模型入口（/v1/messages、/v1/chat/completions、/v1/responses、
// /async/v1/messages）都把 r.Body 直接交给 json.NewDecoder；超限时 Decode
// 返回 *http.MaxBytesError，而不是语法错误。必须先用它区分，否则调用方会
// 看到误导性的 400「请求体不是合法 JSON」。
func IsBodyTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

// WriteBodyTooLarge 返回 413 request_too_large。
//
// 文案同时说明 16 MiB 整包上限与 40 MiB 客户端媒体预算的关系，便于排查
// 「历史截图/附件叠加后整包过大」；不提示重试，因为同一请求重试仍会失败。
func WriteBodyTooLarge(w http.ResponseWriter) {
	WriteJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
		"error": map[string]any{
			"message": fmt.Sprintf("请求体超过 %d MiB 上限：请减少历史图片/附件或拆分请求后重试（客户端媒体预算约 40 MiB，网关整包上限 16 MiB）",
				config.MaxBodyBytes>>20),
			"type": "request_too_large",
			"code": "request_too_large",
		},
	})
}
