// /v1/responses（OpenAI Responses API，服务 Codex CLI 生态）：
// 请求转换 → 复用 chat/completions 的引擎交付与流式解析，输出重编码为
// response.* 事件。契约见 PLAN.md §5.8；previous_response_id（状态化）v1 明确 400。
package openai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"zcode2api/internal/config"
	"zcode2api/internal/gateway"
	"zcode2api/internal/upstream"
)

// ConvertResponsesRequest 把 Responses 请求体转换为 Anthropic Messages 请求体。
func ConvertResponsesRequest(body map[string]any) (map[string]any, error) {
	if prev := strings.TrimSpace(stringOf(body["previous_response_id"])); prev != "" {
		return nil, &convertError{"previous_response_id 暫不支持（無狀態模式：每輪請求攜帶完整歷史）"}
	}

	out := map[string]any{}
	upstream.CopyMetadataSession(out, body)
	if m, ok := body["model"].(string); ok && m != "" {
		out["model"] = m
	}

	// max_output_tokens → max_tokens（缺省 8192，对齐 completions）
	if mt := body["max_output_tokens"]; mt != nil {
		out["max_tokens"] = mt
	} else {
		out["max_tokens"] = float64(8192)
	}

	for _, key := range []string{"temperature", "top_p"} {
		if v, ok := body[key]; ok && v != nil {
			out[key] = v
		}
	}
	if stream, ok := body["stream"]; ok {
		out["stream"] = stream
	}

	if inst, ok := body["instructions"].(string); ok {
		if inst != "" {
			out["system"] = []any{map[string]any{"type": "text", "text": inst}}
		} else if config.PreserveClientContext {
			out["system"] = []any{}
		}
	}

	if err := applyGLM53Reasoning(body, out); err != nil {
		return nil, err
	}

	if err := applyTools(body, out, true); err != nil {
		return nil, err
	}

	input, system, err := splitResponsesInstructions(body["input"])
	if err != nil {
		return nil, err
	}
	if len(system) > 0 || config.PreserveClientContext && system != nil {
		existing, _ := out["system"].([]any)
		if existing == nil {
			existing = []any{}
		}
		out["system"] = append(existing, system...)
	}
	messages, err := convertResponsesInput(input)
	if err != nil {
		return nil, err
	}
	out["messages"] = messages
	return out, nil
}

// 指令保留独立优先级；只复制输入列表，不改调用方的消息对象。
func splitResponsesInstructions(input any) (any, []any, error) {
	items, ok := input.([]any)
	if !ok {
		return input, nil, nil
	}
	ordinary := make([]any, 0, len(items))
	var system []any
	conversationStarted := false
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		role := stringOf(item["role"])
		kind := stringOf(item["type"])
		if !ok || (kind != "" && kind != "message") || (role != "system" && role != "developer") {
			ordinary = append(ordinary, raw)
			if ok && (kind == "" || kind == "message" || kind == "function_call" || kind == "function_call_output") {
				conversationStarted = true
			}
			continue
		}
		blocks, err := responsesContentToBlocks(item["content"])
		if err != nil {
			return nil, nil, err
		}
		for _, rawBlock := range blocks {
			if rawBlock.(map[string]any)["type"] != "text" {
				return nil, nil, &convertError{"system/developer 指令只支持文本"}
			}
		}
		if config.PreserveClientContext && system == nil {
			system = []any{}
		}
		if config.PreserveClientContext && conversationStarted {
			if len(blocks) > 0 {
				ordinary = append(ordinary, raw)
			}
		} else {
			system = append(system, blocks...)
		}
	}
	return ordinary, system, nil
}

// convertResponsesInput 把 Responses input（字符串或 item 数组）转换为
// Anthropic messages。item 类型：message / function_call / function_call_output；
// 其余类型（reasoning 等推理器自有 item）按忽略处理（Codex 默认不回传）。
func convertResponsesInput(input any) ([]any, error) {
	switch v := input.(type) {
	case nil:
		return []any{}, nil
	case string:
		if v == "" {
			return []any{}, nil
		}
		return []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": v},
		}}}, nil
	case []any:
		messages := make([]any, 0, len(v))
		var pendingBlocks []any // 当前 user 消息累积（function_call_output 归并）
		flushUser := func() {
			if len(pendingBlocks) > 0 {
				messages = appendAnthropicMessage(messages, map[string]any{"role": "user", "content": pendingBlocks})
				pendingBlocks = nil
			}
		}
		for _, raw := range v {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch itype, _ := item["type"].(string); itype {
			case "", "message":
				role, _ := item["role"].(string)
				if role == "" {
					role = "user"
				}
				if role == "developer" {
					role = "system"
				}
				if role != "user" && role != "assistant" && role != "system" {
					return nil, &convertError{fmt.Sprintf("不支持的消息角色 %s", role)}
				}
				blocks, err := responsesContentToBlocks(item["content"])
				if err != nil {
					return nil, err
				}
				flushUser()
				messages = appendAnthropicMessage(messages, map[string]any{"role": role, "content": blocks})
			case "function_call":
				// assistant 的历史工具调用 → tool_use block（独立 assistant 消息）
				input := map[string]any{}
				if rawArgs, _ := item["arguments"].(string); strings.TrimSpace(rawArgs) != "" {
					_ = json.Unmarshal([]byte(rawArgs), &input)
				}
				flushUser()
				messages = appendAnthropicMessage(messages, map[string]any{
					"role": "assistant",
					"content": []any{map[string]any{
						"type": "tool_use", "id": item["call_id"],
						"name": item["name"], "input": input,
					}},
				})
			case "function_call_output":
				content, err := responsesToolResultBlocks(item["output"])
				if err != nil {
					return nil, err
				}
				pendingBlocks = append(pendingBlocks, map[string]any{
					"type": "tool_result", "tool_use_id": item["call_id"],
					"content": content,
				})
			default:
				// reasoning 等 item 忽略
			}
		}
		flushUser()
		return messages, nil
	default:
		return nil, &convertError{fmt.Sprintf("input 形态无效: %T", input)}
	}
}

// responsesContentToBlocks 把 message item 的 content（字符串或 parts）转 blocks。
func responsesContentToBlocks(content any) ([]any, error) {
	switch c := content.(type) {
	case nil:
		return []any{}, nil
	case string:
		if c == "" {
			return []any{}, nil
		}
		return []any{map[string]any{"type": "text", "text": c}}, nil
	case []any:
		blocks := make([]any, 0, len(c))
		for _, part := range c {
			p, ok := part.(map[string]any)
			if !ok {
				continue
			}
			switch p["type"] {
			case "", "input_text", "output_text":
				text, _ := p["text"].(string)
				if text == "" {
					continue
				}
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
			case "input_image":
				block, err := imageURLToBlock(map[string]any{"image_url": map[string]any{"url": p["image_url"]}})
				if err != nil {
					return nil, err
				}
				blocks = append(blocks, block)
			default:
				return nil, &convertError{fmt.Sprintf("不支持的 content part 类型 %s", fmt.Sprint(p["type"]))}
			}
		}
		return blocks, nil
	default:
		return nil, &convertError{"message content 形态无效"}
	}
}

// stringOf 安全取字符串。
func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

// ── 响应转换（非流式）────────────────────────────────────────────────────────

// ConvertResponsesResponse 把上游 Anthropic Messages JSON 转换为 Responses 形态。
func ConvertResponsesResponse(payload map[string]any) map[string]any {
	id, _ := payload["id"].(string)
	if _, ok := payload["content"].([]any); !ok || id == "" {
		// 与 Chat 入口一致：不能把缺少消息 ID 的异常对象伪装成成功的 resp_。
		return nil
	}
	output, _ := messageToResponsesOutput(payload)
	status, incompleteDetails := responsesCompletion(payload["stop_reason"])
	if status == "incomplete" && len(output) > 0 {
		output[len(output)-1].(map[string]any)["status"] = "incomplete"
	}
	return map[string]any{
		"id":                  "resp_" + id,
		"object":              "response",
		"created_at":          float64(time.Now().Unix()),
		"model":               payload["model"],
		"status":              status,
		"incomplete_details":  incompleteDetails,
		"error":               nil,
		"output":              output,
		"parallel_tool_calls": true,
		"usage":               responsesUsage(payload["usage"]),
	}
}

// responsesCompletion 区分正常完成与输出预算截断；工具调用结束本身仍是 completed。
func responsesCompletion(stopReason any) (string, any) {
	if stopReason == "max_tokens" {
		return "incomplete", map[string]any{"reason": "max_output_tokens"}
	}
	if isContextWindowStopReason(stopReason) {
		// 保留窗口耗尽的原始语义；客户端至少能区分「正常完成」与「未完成」。
		return "incomplete", map[string]any{"reason": "model_context_window_exceeded"}
	}
	return "completed", nil
}

// messageToResponsesOutput 把 Anthropic content 转换为 output item 数组：
// thinking → reasoning item（summary 承载思考内容）；text block → message item
// （content[0] 为 output_text）；tool_use → function_call item。
// 顺序遵循 Responses 惯例：reasoning → message → function_call。
func messageToResponsesOutput(message map[string]any) ([]any, bool) {
	var calls []any
	texts := []string{}
	reasoning := []string{}
	rawBlocks, _ := message["content"].([]any)
	for _, raw := range rawBlocks {
		block, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch block["type"] {
		case "thinking":
			t, _ := block["thinking"].(string)
			if t != "" {
				reasoning = append(reasoning, t)
			}
		case "text":
			t, _ := block["text"].(string)
			texts = append(texts, t)
		case "tool_use":
			args, err := marshalCompact(block["input"])
			if err != nil {
				args = "{}"
			}
			calls = append(calls, map[string]any{
				"type":      "function_call",
				"id":        "fc_" + stringOf(block["id"]),
				"call_id":   block["id"],
				"name":      block["name"],
				"arguments": args,
				"status":    "completed",
			})
		}
	}
	messageItem := map[string]any{
		"type":   "message",
		"id":     "msg_" + stringOf(message["id"]),
		"role":   "assistant",
		"status": "completed",
		"content": []any{map[string]any{
			"type":        "output_text",
			"text":        strings.Join(texts, ""),
			"annotations": []any{},
		}},
	}
	output := make([]any, 0, 2+len(calls))
	if len(reasoning) > 0 {
		output = append(output, map[string]any{
			"type":   "reasoning",
			"id":     "rs_" + stringOf(message["id"]),
			"status": "completed",
			"summary": []any{map[string]any{
				"type": "summary_text",
				"text": strings.Join(reasoning, ""),
			}},
		})
	}
	if len(texts) > 0 {
		output = append(output, messageItem)
	}
	output = append(output, calls...)
	return output, true
}

// functionCallOutputText 把 function_call_output 的 output 归一成文本。
//
// OpenAI Responses 允许 output 是字符串，也允许是内容块数组——Codex 在工具返回
// 结构化内容时就会发数组。只做字符串断言会把整段工具输出静默变成空串，多轮工具
// 上下文随之丢失（表现为模型「忘了」刚拿到的工具结果）。
//
// 仅用于无法按内容块解释的兜底形态（对象等）；数组形态由 responsesToolResultBlocks
// 逐块转换，图片不会再被序列化成 JSON 文本。
func functionCallOutputText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			if text := functionCallOutputText(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		if text, ok := v["text"].(string); ok && text != "" {
			return text
		}
		// 非文本内容块（图片等）没有 text 字段：退化为紧凑 JSON。
		// 宁可让模型看到原始形态，也不要静默丢内容。
		if len(v) > 0 {
			if encoded, err := marshalCompact(v); err == nil {
				return encoded
			}
		}
	}
	return ""
}

// responsesUsage Anthropic usage → Responses usage（直接 token 计数）。
//
// input_tokens 必须并入缓存读写：Anthropic 把缓存命中/写入的 token 单列在
// cache_read_input_tokens / cache_creation_input_tokens 里，**不计入** input_tokens。
// 只报原始 input_tokens 会让用量严重低估——而 Codex 一类客户端正是按
// input_tokens_details.cached_tokens 判断上下文压缩时机的，恒为 0 会让它一直以为
// 没有缓存命中，从而做出错误的压缩决策。
func responsesUsage(raw any) map[string]any {
	u, _ := raw.(map[string]any)
	num := func(key string) float64 {
		switch v := u[key].(type) {
		case float64:
			return v
		case int:
			return float64(v)
		default:
			return 0
		}
	}
	cacheRead := num("cache_read_input_tokens")
	cacheCreation := num("cache_creation_input_tokens")
	input := num("input_tokens") + cacheRead + cacheCreation
	output := num("output_tokens")
	return map[string]any{
		"input_tokens":  input,
		"output_tokens": output,
		"total_tokens":  input + output,
		"input_tokens_details": map[string]any{
			"cached_tokens":      cacheRead,
			"cache_write_tokens": cacheCreation,
		},
	}
}

// 只展示简短的类型名。整段保留或省略，避免把多字节字符切断。
func validToolPartName(kind string) bool {
	if kind == "" || len(kind) > 64 {
		return false
	}
	return strings.IndexFunc(kind, unicode.IsControl) < 0
}

func unsupportedToolPartText(raw any) string {
	const fallback = "[不支持的 function_call_output 内容块]"
	kind, ok := raw.(string)
	if !ok || !validToolPartName(kind) {
		return fallback
	}
	return "[不支持的 function_call_output 内容块: " + kind + "]"
}

// responsesToolResultBlocks 把 function_call_output.output 转成 Anthropic tool_result
// 的 content 块数组。
//
// Responses 的 output 可以是字符串，也可以是内容块数组（Codex 在工具返回图片或
// 结构化内容时会发数组）。文本按原顺序保留；input_image 复用用户图片的
// imageURLToBlock 生成 Anthropic image block；input_file 与未知块只给有界占位文本，
// 绝不把 file_data 或 Base64 序列化进正文——否则一张工具截图会变成数万字符的 JSON
// 文本送进上下文，既丢语义又浪费窗口。
func responsesToolResultBlocks(raw any) ([]any, error) {
	switch v := raw.(type) {
	case nil:
		return []any{map[string]any{"type": "text", "text": ""}}, nil
	case string:
		return []any{map[string]any{"type": "text", "text": v}}, nil
	case []any:
		blocks := make([]any, 0, len(v))
		for _, part := range v {
			p, ok := part.(map[string]any)
			if !ok {
				if text, isText := part.(string); isText && text != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": text})
				}
				continue
			}
			switch p["type"] {
			case "", "input_text", "output_text", "text":
				if text, _ := p["text"].(string); text != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": text})
				}
			case "input_image":
				imagePart := map[string]any{"image_url": map[string]any{"url": p["image_url"]}}
				if inner, ok := p["image_url"].(map[string]any); ok {
					imagePart = map[string]any{"image_url": inner}
				}
				block, err := imageURLToBlock(imagePart)
				if err != nil {
					return nil, &convertError{"function_call_output 的 input_image 无效: " + err.Error()}
				}
				blocks = append(blocks, block)
			case "input_file":
				blocks = append(blocks, map[string]any{
					"type": "text", "text": "[input_file 内容未转发：网关不支持在工具结果中转发文件]",
				})
			default:
				blocks = append(blocks, map[string]any{
					"type": "text", "text": unsupportedToolPartText(p["type"]),
				})
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": ""})
		}
		return blocks, nil
	case map[string]any:
		// 单对象也可能只是工具返回的业务数据（如 type=weather）。
		// 显式媒体字段优先按内容块处理，避免未知媒体被整个序列化。
		rawKind, typed := v["type"]
		kind := stringOf(rawKind)
		switch kind {
		case "input_text", "output_text", "text", "input_image", "input_file":
			return responsesToolResultBlocks([]any{v})
		}
		_, hasImage := v["image_url"]
		_, hasFile := v["file_data"]
		_, hasData := v["data"]
		inlineMedia := hasData && (kind == "image" || kind == "file" || kind == "audio" || kind == "video")
		if hasImage || hasFile || inlineMedia || (typed && !validToolPartName(kind)) {
			return []any{map[string]any{"type": "text", "text": unsupportedToolPartText(rawKind)}}, nil
		}
		if !typed {
			return []any{map[string]any{"type": "text", "text": functionCallOutputText(v)}}, nil
		}
		// 业务对象的 text 也只是一个字段，不能因此省略其余字段。
		text, err := marshalCompact(v)
		if err != nil {
			return nil, &convertError{"工具结果对象无法转换为 JSON"}
		}
		return []any{map[string]any{"type": "text", "text": text}}, nil
	default:
		return []any{map[string]any{"type": "text", "text": functionCallOutputText(raw)}}, nil
	}
}

// ── HTTP 层 ──────────────────────────────────────────────────────────────────

func (h *Handler) handleResponses(w http.ResponseWriter, r *http.Request) {
	if e := h.Auth.VerifyGatewayKey(r); e != nil {
		gateway.WriteAuthError(w, e)
		return
	}

	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if gateway.IsBodyTooLarge(err) {
			gateway.WriteBodyTooLarge(w)
			return
		}
		writeError(w, http.StatusBadRequest, "请求体不是合法 JSON", "invalid_request_error")
		return
	}

	anthropicReq, err := ConvertResponsesRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	if !gateway.ModelAllowed(anthropicReq["model"]) {
		writeError(w, http.StatusBadRequest,
			"模型 "+gateway.AnyToString(anthropicReq["model"])+" 不在可用清單內，僅支持 "+
				strings.Join(gateway.PublishedModels(), ", "), "invalid_request_error")
		return
	}
	gateway.NormalizeBody(anthropicReq, false)

	stream, _ := body["stream"].(bool)
	parallelTools := true
	if parallel, ok := body["parallel_tool_calls"].(bool); ok {
		parallelTools = parallel
	}
	result := h.Engine.RunMessages(r.Context(), anthropicReq, gateway.IncomingHeaders(r),
		func(d gateway.Delivery) error {
			if stream {
				return deliverResponsesStream(w, d, parallelTools)
			}
			return deliverResponsesJSON(w, d, parallelTools)
		})
	if result.Delivered {
		// abort 策略：不让 chunked 正常收尾，直接断开（客户端按传输错误重试）。
		if result.AbortConnection {
			panic(http.ErrAbortHandler)
		}
		return
	}
	gateway.WriteRunResult(w, result)
}

// deliverResponsesJSON 非流式交付。
func deliverResponsesJSON(w http.ResponseWriter, d gateway.Delivery, parallelTools bool) error {
	buffered, err := io.ReadAll(d.Body)
	if err != nil {
		return err
	}
	var payload map[string]any
	if err := json.Unmarshal(buffered, &payload); err != nil {
		writeError(w, http.StatusBadGateway, "上游响应不是合法 JSON", "invalid_upstream_response")
		return nil
	}
	if isContextWindowStopReason(payload["stop_reason"]) && !messageHasContent(payload) {
		writeContextWindowExceeded(w)
		return gateway.NewBusinessFailureError(contextWindowExceededMessage())
	}
	converted := ConvertResponsesResponse(payload)
	if converted == nil {
		writeError(w, http.StatusBadGateway, "上游响应缺少消息内容", "invalid_upstream_response")
		return nil
	}
	converted["parallel_tool_calls"] = parallelTools
	gateway.WriteJSON(w, http.StatusOK, converted)
	return nil
}

// deliverResponsesStream 流式交付：上游 SSE → response.* 事件流。
func deliverResponsesStream(w http.ResponseWriter, d gateway.Delivery, parallelTools bool) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	err := reencodeResponsesSSE(d.Body, func(event string) error {
		if _, werr := io.WriteString(w, event); werr != nil {
			return werr
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}, parallelTools)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, d.Body)
	return err
}
