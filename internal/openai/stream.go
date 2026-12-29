// 流式重编码：上游 Anthropic SSE 事件流 → OpenAI chat.completion.chunk 流。
// 不是透传：逐事件解析后按 §5.7 重新编码（ping 丢弃、[DONE] 收尾）。
package openai

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"zcode2api/internal/config"
	"zcode2api/internal/gateway"
)

// reencodeSSE 读取上游 SSE 流并写出 OpenAI chunk 流；includeUsage 为 true 时
// 终止前附 usage chunk。write 只接收 `data: ...\n\n` 形态的完整事件。
// 返回 write 或读取的错误（客户端中断由调用方经 write 错误感知）。
func reencodeSSE(body io.Reader, includeUsage bool, write func(string) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	enc := &sseEncoder{write: write, includeUsage: includeUsage}
	event := ""
	var data strings.Builder

	flush := func() error { return enc.dispatch(event, data.String()) }
	reset := func() { event, data = "", strings.Builder{} }

	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		case line == "":
			if err := flush(); err != nil {
				return enc.fail(err)
			}
			reset()
		}
		// 注释行（: keepalive）与其他行忽略
	}
	if err := scanner.Err(); err != nil {
		return enc.fail(err)
	}
	// 流以事件收尾而非空行时同样分发
	if event != "" || data.Len() > 0 {
		if err := flush(); err != nil {
			return enc.fail(err)
		}
	}
	if !enc.finished {
		return enc.fail(fmt.Errorf("上游串流在 message_stop 之前结束: %w", io.ErrUnexpectedEOF))
	}
	return nil
}

// sseEncoder 持有跨事件的流状态（id/model/tool 序号/usage）。
type sseEncoder struct {
	write func(string) error

	id           string
	model        string
	tools        map[int]*chatStreamTool // Anthropic block index → 独立工具状态
	toolOrder    []*chatStreamTool
	unprojected  unprojectedBlocks // 只占位、不投影的块（MCP / 内建服务端工具）
	finished     bool
	stopReason   string         // message_delta 的原始终止原因（上下文超限需要延迟到 message_stop 决定收尾）
	contentSeen  bool           // 是否已经输出正文/思考/工具调用
	inputUsage   map[string]any // message_start 的 usage（input 系）
	outputUsage  map[string]any // message_delta 的 usage（output）
	includeUsage bool
}

type chatStreamTool struct {
	index   float64
	initial string
	hasArgs bool
	closed  bool
}

// ── 不进入 OpenAI 投影的上游块 ────────────────────────────────────────────────

// unprojectedBlocks 记录上游流里出现、但 OpenAI 两种对外形态都无法表达的内容块：
// Anthropic block index → 块类型。
//
// 覆盖 MCP 工具（mcp_tool_use / mcp_tool_result）与内建服务端工具
// （server_tool_use 及其各类结果块）。它们由上游自己执行：网关既不能把它们变成
// 客户端要执行的 tool_calls，也没有 OpenAI 侧的工具结果形态可以回传，所以只登记占位：
//   - 同 index 的 input_json_delta 被安全丢弃，不再被误判成「工具参数引用了未声明的
//     内容块」而中断整条本可正常收尾的流；
//   - 不占用 tool_calls / output_item 的序号，正文与普通函数工具的索引保持不变。
type unprojectedBlocks map[int]string

// add 登记一个占位块。
func (m *unprojectedBlocks) add(index int, blockType string) {
	if *m == nil {
		*m = map[int]string{}
	}
	(*m)[index] = blockType
}

// has 报告该 index 是否已登记为不投影的占位块。
func (m unprojectedBlocks) has(index int) bool {
	_, ok := m[index]
	return ok
}

// isUnprojectedBlockType 判断块类型是否属于「不进入 OpenAI 投影」的一类。
func isUnprojectedBlockType(blockType string) bool {
	switch blockType {
	case "mcp_tool_use", "server_tool_use", "mcp_tool_result":
		return true
	}
	// 兜底：上游按 xxx_tool_use / xxx_tool_result 命名的新增服务端执行块
	// （web_search_tool_result、code_execution_tool_result 等）。tool_use /
	// tool_result 自身比后缀少一个下划线，不会被误吞。
	return strings.HasSuffix(blockType, "_tool_use") || strings.HasSuffix(blockType, "_tool_result")
}

// dispatch 分发一个已解析的上游事件。
func (e *sseEncoder) dispatch(event, data string) error {
	if data == "" || data == "[DONE]" || e.finished {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return fmt.Errorf("上游串流事件不是合法 JSON: %w", err)
	}
	if event == "" {
		event, _ = payload["type"].(string)
	}

	switch event {
	case "message_start":
		return e.onMessageStart(payload)
	case "content_block_start":
		return e.onContentBlockStart(payload)
	case "content_block_delta":
		return e.onContentBlockDelta(payload)
	case "content_block_stop":
		index, _ := payload["index"].(float64)
		tool := e.tools[int(index)]
		if err := e.flushToolInput(tool); err != nil {
			return err
		}
		if tool != nil {
			tool.closed = true
		}
		return nil
	case "message_delta":
		return e.onMessageDelta(payload)
	case "message_stop":
		return e.onMessageStop()
	case "error":
		// 专用错误类型：引擎据此把它与线路掐断区分开，不计断流（见 gateway.UpstreamErrorEvent）。
		return gateway.NewUpstreamErrorEvent(payload)
	default:
		// ping 等无内容事件丢弃
		return nil
	}
}

func (e *sseEncoder) onMessageStart(payload map[string]any) error {
	message, _ := payload["message"].(map[string]any)
	if message == nil {
		return nil
	}
	e.id = newChunkID(stringOr(message["id"], "unknown"))
	e.model = stringOr(message["model"], "")
	if u, ok := message["usage"].(map[string]any); ok {
		e.inputUsage = u
	}
	// 首 chunk：delta 带 role（OpenAI 惯例 content 以空串开场）
	return e.emit(chunk(e.id, e.model, map[string]any{"role": "assistant", "content": ""}, nil))
}

func (e *sseEncoder) onContentBlockStart(payload map[string]any) error {
	block, _ := payload["content_block"].(map[string]any)
	if block == nil {
		return nil
	}
	kind, _ := block["type"].(string)
	index, hasIndex := payload["index"].(float64)
	if isUnprojectedBlockType(kind) {
		// 只登记占位：投影成 tool_calls 会让客户端去执行一个上游已经执行过的工具。
		// 缺 index 的畸形事件不登记，否则会把 index 0 上真正的函数工具参数一起吞掉。
		if hasIndex {
			e.unprojected.add(int(index), kind)
		}
		return nil
	}
	switch kind {
	case "text", "thinking":
		text, _ := block[kind].(string)
		if text == "" {
			return nil
		}
		e.contentSeen = true
		key := "content"
		if kind == "thinking" {
			key = "reasoning_content"
		}
		return e.emit(chunk(e.id, e.model, map[string]any{key: text}, nil))
	case "tool_use":
		e.contentSeen = true
	default:
		return nil
	}
	toolIndex := float64(len(e.toolOrder))
	if e.tools == nil {
		e.tools = map[int]*chatStreamTool{}
	}
	input := block["input"]
	if input == nil {
		input = map[string]any{}
	}
	initial, err := marshalCompact(input)
	if err != nil {
		return err
	}
	tool := &chatStreamTool{index: toolIndex, initial: initial}
	e.tools[int(index)] = tool
	e.toolOrder = append(e.toolOrder, tool)
	delta := map[string]any{"tool_calls": []any{map[string]any{
		"index": toolIndex,
		"id":    block["id"],
		"type":  "function",
		"function": map[string]any{
			"name":      block["name"],
			"arguments": "",
		},
	}}}
	return e.emit(chunk(e.id, e.model, delta, nil))
}

func (e *sseEncoder) onContentBlockDelta(payload map[string]any) error {
	deltaObj, _ := payload["delta"].(map[string]any)
	if deltaObj == nil {
		return nil
	}
	switch deltaObj["type"] {
	case "text_delta":
		text, _ := deltaObj["text"].(string)
		if text == "" {
			return nil
		}
		e.contentSeen = true
		return e.emit(chunk(e.id, e.model, map[string]any{"content": text}, nil))
	case "input_json_delta":
		index, _ := payload["index"].(float64)
		if e.unprojected.has(int(index)) {
			// 占位块的参数属于 MCP / 内建服务端工具：上游已执行，网关不代跑，
			// 丢弃增量即可；判成协议错误会白白中断后面仍可交付的正文。
			return nil
		}
		tool := e.tools[int(index)]
		if tool == nil {
			return fmt.Errorf("上游工具参数引用了未声明的内容块 %d", int(index))
		}
		partial, _ := deltaObj["partial_json"].(string)
		if partial == "" {
			return nil
		}
		e.contentSeen = true
		return e.emitToolArguments(tool, partial)
	case "thinking_delta":
		// 扩展思考增量 → reasoning_content（DeepSeek / GLM 系 OpenAI 兼容端点的
		// 惯例字段：增量只带 reasoning_content，不带 content，客户端据此渲染思考过程）
		text, _ := deltaObj["thinking"].(string)
		if text == "" {
			return nil
		}
		e.contentSeen = true
		return e.emit(chunk(e.id, e.model, map[string]any{"reasoning_content": text}, nil))
	case "signature_delta":
		// 思考签名仅供上游校验，属内部凭据，不向客户端暴露
		return nil
	default:
		// 其余未知增量忽略
		return nil
	}
}

func (e *sseEncoder) onMessageDelta(payload map[string]any) error {
	if u, ok := payload["usage"].(map[string]any); ok {
		// 输入/cache 可在更早的 delta 补报，最后一次更新未必带齐所有累计值。
		e.outputUsage = mergeRawUsage(e.outputUsage, u)
	}
	deltaObj, _ := payload["delta"].(map[string]any)
	rawStop := stringOf(deltaObj["stop_reason"])
	if rawStop == "" {
		return nil // 纯 usage 更新不是终止信号
	}
	e.stopReason = rawStop
	if isContextWindowStopReason(rawStop) {
		// 先不 emit finish：等 message_stop 时按是否已有正文/工具决定
		// 发错误 chunk 还是 finish_reason=length。
		return nil
	}
	stopReason := mapStopReason(rawStop)
	for _, tool := range e.toolOrder {
		if err := e.flushToolInput(tool); err != nil {
			return err
		}
	}
	return e.emit(chunk(e.id, e.model, map[string]any{}, stopReason))
}

func (e *sseEncoder) onMessageStop() error {
	if e.finished {
		return nil
	}
	for _, tool := range e.toolOrder {
		if err := e.flushToolInput(tool); err != nil {
			return err
		}
	}
	if isContextWindowStopReason(e.stopReason) && !e.contentSeen && len(e.toolOrder) == 0 {
		// 空结果 + 上下文超限：送一个可识别的错误 chunk，而不是 finish_reason=stop
		// 让客户端把本轮当成正常完成（4.2.3 客户端据此压缩会话后重试）。
		e.finished = true
		if err := e.emit(map[string]any{"error": map[string]any{
			"message": contextWindowExceededMessage(),
			"type":    "invalid_request_error",
			"code":    "context_length_exceeded",
		}}); err != nil {
			return err
		}
		// 已向客户端发出错误事件，但请求统计必须按失败记账；使用业务失败类型，
		// 避免引擎把它计入线路断流/连击，同时保留 usage 累计。
		return gateway.NewBusinessFailureError(contextWindowExceededMessage())
	}
	if isContextWindowStopReason(e.stopReason) {
		// 已有正文/工具调用：保留已交付内容，只把结束原因从默认的 stop 改成 length。
		if err := e.emit(chunk(e.id, e.model, map[string]any{}, "length")); err != nil {
			return err
		}
	}
	if e.includeUsage {
		merged := mergeUsage(e.inputUsage, e.outputUsage)
		data, err := marshalCompact(usageChunk(e.id, e.model, merged))
		if err != nil {
			return err
		}
		if err := e.write("data: " + data + "\n\n"); err != nil {
			return err
		}
	}
	if err := e.write("data: [DONE]\n\n"); err != nil {
		return err
	}
	e.finished = true
	return nil
}

func (e *sseEncoder) emitToolArguments(tool *chatStreamTool, arguments string) error {
	tool.hasArgs = true
	delta := map[string]any{"tool_calls": []any{map[string]any{
		"index": tool.index, "function": map[string]any{"arguments": arguments},
	}}}
	return e.emit(chunk(e.id, e.model, delta, nil))
}

func (e *sseEncoder) flushToolInput(tool *chatStreamTool) error {
	if tool == nil || tool.hasArgs {
		return nil
	}
	return e.emitToolArguments(tool, tool.initial)
}

// fail 通过终止 chunk 交付失败，同时返回错误，避免引擎把中断串流累计为完整交付。
//
// 终止形态跟随 config.TruncateTerminal（与 /v1/messages 同一套语义，见
// internal/gateway/truncate.go）：OpenAI 生态的客户端只看状态码/错误类型，
// overloaded_error 是它们普遍会重试的那一类。
func (e *sseEncoder) fail(cause error) error {
	if e.finished {
		return cause
	}
	switch config.TruncateTerminal {
	case config.TruncateTerminalAbort:
		e.finished = true
		return &gateway.AbortedDeliveryError{Err: cause}
	case config.TruncateTerminalGraceful:
		// 收敛成正常结束：finish chunk + [DONE]，客户端不会把本轮判成失败。
		// 流还没开始时没有可收敛的消息（客户端连 chunk id 都没见过）→ 退回错误 chunk。
		if !e.canFinishGracefully() {
			break
		}
		e.finished = true
		if err := e.emit(chunk(e.id, e.model, map[string]any{}, "stop")); err != nil {
			return err
		}
		if err := e.write("data: [DONE]\n\n"); err != nil {
			return err
		}
		return cause
	}
	e.finished = true
	errorType, errorCode := "upstream_stream_error", "server_error"
	if config.TruncateTerminal != config.TruncateTerminalLegacy {
		errorType, errorCode = "overloaded_error", "overloaded_error"
	}
	if err := e.emit(map[string]any{"error": map[string]any{
		"message": cause.Error(), "type": errorType, "code": errorCode,
	}}); err != nil {
		return err
	}
	return cause
}

// canFinishGracefully 检查全部工具，交错输出时不能只看最后一个块。
func (e *sseEncoder) canFinishGracefully() bool {
	if e.id == "" {
		return false
	}
	for _, tool := range e.toolOrder {
		if !tool.closed {
			return false
		}
	}
	return true
}

// emit 序列化并写出一个 chunk 事件。
func (e *sseEncoder) emit(payload map[string]any) error {
	data, err := marshalCompact(payload)
	if err != nil {
		return err
	}
	return e.write("data: " + data + "\n\n")
}

// mergeUsage 合并 message_start（input 系）与 message_delta（output）的 usage。
func mergeUsage(input, output map[string]any) map[string]any {
	return mapUsage(mergeRawUsage(input, output))
}

// mergeRawUsage 逐键合并两段原始 usage，**数值键取较大者**而非后者覆盖前者。
//
// Anthropic 的流式 usage 分两处到达：message_start 带完整 input（含缓存两系），
// message_delta 只带 output——但它常把 input_tokens 一并补发为 0。按后者覆盖会把
// 已有用量清零，客户端据此算出的计费与上下文占用都会错。
func mergeRawUsage(input, output map[string]any) map[string]any {
	merged := make(map[string]any, len(input)+len(output))
	for k, v := range input {
		merged[k] = v
	}
	for k, v := range output {
		if current, ok := merged[k]; ok {
			if a, aok := usageNumber(current); aok {
				if b, bok := usageNumber(v); bok && b < a {
					continue // 已有更大的数值，保留它
				}
			}
		}
		merged[k] = v
	}
	return merged
}

// usageNumber 把 usage 里的数值归一成 float64；非数值返回 false。
func usageNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// stringOr 取字符串值，nil 或空时回退。
func stringOr(v any, fallback string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return fallback
}
