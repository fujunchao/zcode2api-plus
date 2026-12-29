// /v1/responses 测试：请求转换、响应转换、流式重编码、previous_response_id 400、
// 以及复用 fixture 的端到端链路。
package openai

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestResponsesConvertStringInput(t *testing.T) {
	got, err := ConvertResponsesRequest(map[string]any{
		"model":             "glm-5.3-flash",
		"instructions":      "你是助手",
		"input":             "你好",
		"max_output_tokens": float64(512),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["max_tokens"] != float64(512) {
		t.Fatalf("max_output_tokens 未映射: %v", got["max_tokens"])
	}
	sys, _ := got["system"].([]any)
	if len(sys) != 1 || sys[0].(map[string]any)["text"] != "你是助手" {
		t.Fatalf("instructions 未转 system: %v", got["system"])
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("应 1 条消息: %v", msgs)
	}
	msg := msgs[0].(map[string]any)
	if msg["role"] != "user" {
		t.Fatalf("角色应为 user: %v", msg)
	}
}

func TestResponsesConvertItems(t *testing.T) {
	got, err := ConvertResponsesRequest(map[string]any{
		"model": "glm-5.3-flash",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": "查天气"},
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "get_weather", "arguments": `{"city":"台北"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "晴 28 度"},
			map[string]any{"type": "reasoning", "summary": "略"}, // 忽略
		},
		"tools": []any{map[string]any{
			"type": "function", "name": "get_weather", "description": "查天气",
			"parameters": map[string]any{"type": "object"},
		}},
		"reasoning": map[string]any{"effort": "high"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tools, _ := got["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "get_weather" {
		t.Fatalf("扁平 tools 未转换: %v", got["tools"])
	}
	oc, _ := got["output_config"].(map[string]any)
	if oc["effort"] != "high" {
		t.Fatalf("reasoning.effort 未映射: %v", got["output_config"])
	}
	if _, invented := got["thinking"]; invented {
		t.Fatalf("原生 effort 不应再被替换成固定思考预算: %v", got["thinking"])
	}
	msgs, _ := got["messages"].([]any)
	// user → assistant(tool_use) → user(tool_result) 共 3 条
	if len(msgs) != 3 {
		t.Fatalf("应 3 条消息: %v", msgs)
	}
	if msgs[1].(map[string]any)["role"] != "assistant" {
		t.Fatalf("function_call 应成 assistant 消息: %v", msgs[1])
	}
	last := msgs[2].(map[string]any)
	if last["role"] != "user" {
		t.Fatalf("function_call_output 应成 user 消息: %v", last)
	}
	block := last["content"].([]any)[0].(map[string]any)
	if block["type"] != "tool_result" || block["tool_use_id"] != "call_1" {
		t.Fatalf("tool_result 绑定不符: %v", block)
	}
}

func TestResponsesPreviousResponseIDRejected(t *testing.T) {
	_, err := ConvertResponsesRequest(map[string]any{
		"model": "glm-5.3-flash", "previous_response_id": "resp_x", "input": "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "previous_response_id") {
		t.Fatalf("previous_response_id 应 400: %v", err)
	}
}

func TestResponsesConvertResponseShape(t *testing.T) {
	got := ConvertResponsesResponse(map[string]any{
		"id": "msg_a", "model": "GLM-5.3", "stop_reason": "tool_use",
		"usage": map[string]any{"input_tokens": 6, "output_tokens": 3},
		"content": []any{
			map[string]any{"type": "text", "text": "部分"},
			map[string]any{"type": "tool_use", "id": "call_1", "name": "f", "input": map[string]any{"a": 1}},
		},
	})
	if got == nil {
		t.Fatal("不应返回 nil")
	}
	if got["object"] != "response" || got["status"] != "completed" {
		t.Fatalf("顶层形态不符: %v", got)
	}
	output, _ := got["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("应 2 个 output item: %v", output)
	}
	msgItem := output[0].(map[string]any)
	if msgItem["type"] != "message" {
		t.Fatalf("首 item 应为 message: %v", msgItem)
	}
	text := msgItem["content"].([]any)[0].(map[string]any)
	if text["type"] != "output_text" || text["text"] != "部分" {
		t.Fatalf("output_text 不符: %v", text)
	}
	call := output[1].(map[string]any)
	if call["type"] != "function_call" || call["call_id"] != "call_1" || call["arguments"] != `{"a":1}` {
		t.Fatalf("function_call item 不符: %v", call)
	}
	usage := got["usage"].(map[string]any)
	if usage["input_tokens"] != float64(6) || usage["total_tokens"] != float64(9) {
		t.Fatalf("usage 不符: %v", usage)
	}
}

func TestResponsesStreamEvents(t *testing.T) {
	upstream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","model":"GLM-5.3","usage":{"input_tokens":4}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"你好"}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c1","name":"f"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"output_tokens":2}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	var events []string
	if err := reencodeResponsesSSE(strings.NewReader(upstream), func(ev string) error {
		events = append(events, ev)
		return nil
	}, true); err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(events))
	for _, ev := range events {
		name := strings.SplitN(ev, "\n", 2)[0]
		names = append(names, strings.TrimPrefix(name, "event: "))
	}
	want := []string{
		"response.created", "response.in_progress", "response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.output_item.added", "response.function_call_arguments.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.function_call_arguments.done", "response.output_item.done",
		"response.completed",
	}
	if len(names) != len(want) {
		t.Fatalf("事件序列不符: %v", names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("第 %d 个事件应为 %s，得到 %s", i, want[i], names[i])
		}
	}

	// completed 事件携带完整 output 与 usage
	var payload map[string]any
	for _, ev := range events {
		if strings.Contains(ev, "response.completed") {
			dataLine := strings.SplitN(ev, "\n", 2)[1]
			if err := json.Unmarshal([]byte(strings.TrimPrefix(dataLine, "data: ")), &payload); err != nil {
				t.Fatal(err)
			}
		}
	}
	resp, _ := payload["response"].(map[string]any)
	if resp["status"] != "completed" {
		t.Fatalf("completed 状态不符: %v", resp)
	}
	output, _ := resp["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("completed 应含 message + function_call: %v", output)
	}
	usage, _ := resp["usage"].(map[string]any)
	if usage["input_tokens"] != float64(4) || usage["output_tokens"] != float64(2) {
		t.Fatalf("completed usage 不符: %v", usage)
	}

	// output_item.added 与 function_call_arguments.delta 必须用同一个 item_id，
	// 否则客户端无法把参数增量关联到对应工具调用。
	var addedID, deltaID string
	for _, ev := range events {
		data := strings.TrimPrefix(strings.SplitN(ev, "\n", 2)[1], "data: ")
		var obj map[string]any
		if json.Unmarshal([]byte(data), &obj) != nil {
			continue
		}
		switch {
		case strings.Contains(ev, "response.output_item.added"):
			if item, ok := obj["item"].(map[string]any); ok {
				addedID = stringOf(item["id"])
			}
		case strings.Contains(ev, "response.function_call_arguments.delta"):
			deltaID = stringOf(obj["item_id"])
		}
	}
	if addedID == "" || deltaID == "" {
		t.Fatalf("未捕获到 item id: added=%q delta=%q", addedID, deltaID)
	}
	if addedID != deltaID {
		t.Fatalf("item_id 必须一致: added=%q delta=%q", addedID, deltaID)
	}
}

func TestResponsesE2ENonStream(t *testing.T) {
	f := newFixture(t)
	f.setResponder(func(int) (int, string, string) {
		return http.StatusOK, "application/json",
			`{"id":"msg_a","type":"message","role":"assistant","model":"GLM-5.3",
			  "stop_reason":"end_turn","usage":{"input_tokens":6,"output_tokens":3},
			  "content":[{"type":"text","text":"回答"}]}`
	})
	code, body := post(f, t, "sk-test", `{"model":"glm-5.3-flash","input":"你好"}`)
	if code != http.StatusOK {
		t.Fatalf("应 200: %d %s", code, body)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["object"] != "response" {
		t.Fatalf("应 response 对象: %s", body)
	}
	up := f.lastUpstream()
	if up.Body["max_tokens"] != float64(8192) {
		t.Fatalf("缺省 max_tokens 应 8192: %v", up.Body["max_tokens"])
	}
}

func TestResponsesE2EStream(t *testing.T) {
	f := newFixture(t)
	f.setResponder(func(int) (int, string, string) {
		return http.StatusOK, "text/event-stream",
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"GLM-5.3\",\"usage\":{\"input_tokens\":4}}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"回复\"}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	})
	code, body := post(f, t, "sk-test", `{"model":"glm-5.3-flash","input":"hi","stream":true}`)
	if code != http.StatusOK {
		t.Fatalf("应 200: %d %s", code, body)
	}
	if !strings.Contains(body, "event: response.created") ||
		!strings.Contains(body, "event: response.output_text.delta") ||
		!strings.Contains(body, "event: response.completed") {
		t.Fatalf("response.* 事件缺失: %s", body)
	}
}

// post /v1/responses 请求助手（与 postChat 同源 fixture）。
func post(f *fixture, t *testing.T, key, payload string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/responses", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := f.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw := make([]byte, 0)
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		raw = append(raw, buf[:n]...)
		if err != nil {
			break
		}
	}
	return resp.StatusCode, string(raw)
}

// ── 思维链（§5.8 增量）────────────────────────────────────────────────────────

func TestResponsesThinkingBecomesReasoningItem(t *testing.T) {
	got := ConvertResponsesResponse(map[string]any{
		"id": "msg_r", "model": "GLM-5.3", "stop_reason": "end_turn",
		"usage": map[string]any{"input_tokens": 5, "output_tokens": 7},
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "先想", "signature": "c2ln"},
			map[string]any{"type": "text", "text": "答案 2"},
		},
	})
	if got == nil {
		t.Fatal("不应返回 nil")
	}
	output, _ := got["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("应 reasoning + message 两个 item: %v", output)
	}
	reasoning := output[0].(map[string]any)
	if reasoning["type"] != "reasoning" || reasoning["status"] != "completed" {
		t.Fatalf("首 item 应为 reasoning: %v", reasoning)
	}
	summary, _ := reasoning["summary"].([]any)
	if len(summary) != 1 || summary[0].(map[string]any)["text"] != "先想" {
		t.Fatalf("summary 未承载思考内容: %v", reasoning["summary"])
	}
	msgItem := output[1].(map[string]any)
	if msgItem["type"] != "message" {
		t.Fatalf("次 item 应为 message: %v", msgItem)
	}
	if text := msgItem["content"].([]any)[0].(map[string]any); text["text"] != "答案 2" {
		t.Fatalf("正文不应被思考内容污染: %v", text)
	}
}

func TestResponsesStreamEmitsReasoningEvents(t *testing.T) {
	upstream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m9","model":"GLM-5.3","usage":{"input_tokens":4}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"先想一下"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"答案是 2"}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	var events []string
	if err := reencodeResponsesSSE(strings.NewReader(upstream), func(ev string) error {
		events = append(events, ev)
		return nil
	}, true); err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(events))
	for _, ev := range events {
		names = append(names, strings.TrimPrefix(strings.SplitN(ev, "\n", 2)[0], "event: "))
	}
	want := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.reasoning_summary_text.done",
		"response.reasoning_summary_part.done",
		"response.output_item.done",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(names) != len(want) {
		t.Fatalf("事件序列不符: %v", names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("第 %d 个事件应为 %s: %v", i, want[i], names)
		}
	}

	last := events[len(events)-1]
	if !strings.Contains(last, `"type":"summary_text"`) || !strings.Contains(last, "先想一下") {
		t.Fatalf("reasoning summary 未回填思考内容: %s", last)
	}
	// reasoning item 必须排在 message item 之前（与 output_index 分配一致）
	if r, m := strings.Index(last, `"type":"reasoning"`), strings.Index(last, `"type":"message"`); r < 0 || m < 0 || r > m {
		t.Fatalf("reasoning item 应排在 message 之前: %s", last)
	}
	if strings.Contains(last, "c2ln") {
		t.Fatalf("思考签名不应出现在响应中: %s", last)
	}
}

// function_call_output 的 output 允许是内容块数组——Codex 在工具返回结构化内容时
// 就会发数组。只做字符串断言会把整段工具输出静默变成空串。
func TestFunctionCallOutputAcceptsContentArray(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want string
	}{
		{"字符串", "plain", "plain"},
		{"单元素数组", []any{map[string]any{"type": "input_text", "text": "from-array"}}, "from-array"},
		{"多元素数组", []any{
			map[string]any{"type": "input_text", "text": "a"},
			map[string]any{"type": "text", "text": "b"},
		}, "a\nb"},
		{"单个内容块", map[string]any{"type": "input_text", "text": "one"}, "one"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := functionCallOutputText(c.raw); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
	// 数组里的图片块走结构化转换，不再把整个对象序列化成 JSON 文本。
	blocks, err := responsesToolResultBlocks([]any{
		map[string]any{"type": "input_image", "image_url": "data:image/png;base64,QUJD"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "image" {
		t.Fatalf("图片块应转成 Anthropic image block: %v", blocks)
	}
	encoded, _ := json.Marshal(blocks)
	if strings.Contains(string(encoded), "input_image") || strings.Contains(string(encoded), "image_url") {
		t.Fatalf("图片块不应被序列化成文本: %s", encoded)
	}
}

// 数组形态必须真的穿过转换链路进到 tool_result，而不只是辅助函数能解析。
func TestFunctionCallOutputArrayReachesToolResult(t *testing.T) {
	msgs, err := convertResponsesInput([]any{
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "call_1",
			"output": []any{
				map[string]any{"type": "input_text", "text": "tool-said-hi"},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64,QUJD"},
			}},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "tool-said-hi") {
		t.Fatalf("数组形态的工具输出丢失: %s", encoded)
	}
	if !strings.Contains(string(encoded), "tool_result") {
		t.Fatalf("应转换为 tool_result: %s", encoded)
	}
	if !strings.Contains(string(encoded), `"type":"image"`) || !strings.Contains(string(encoded), `"media_type":"image/png"`) ||
		!strings.Contains(string(encoded), `"data":"QUJD"`) {
		t.Fatalf("工具结果里的图片块未进入上游请求: %s", encoded)
	}
	if strings.Contains(string(encoded), "input_image") || strings.Contains(string(encoded), "image_url") {
		t.Fatalf("工具图片不应退化成文本 JSON: %s", encoded)
	}
}

// 图片、文本交错时顺序必须保持；图片走 base64 image block，文本块原样保留。
func TestResponsesToolResultBlocksPreserveOrder(t *testing.T) {
	blocks, err := responsesToolResultBlocks([]any{
		map[string]any{"type": "input_text", "text": "before"},
		map[string]any{"type": "input_image", "image_url": "data:image/png;base64,QUJD"},
		map[string]any{"type": "input_text", "text": "after"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("应保留 3 个内容块: %v", blocks)
	}
	if blocks[0].(map[string]any)["type"] != "text" || blocks[0].(map[string]any)["text"] != "before" {
		t.Fatalf("首个文本块顺序或内容不符: %v", blocks[0])
	}
	image := blocks[1].(map[string]any)
	source, _ := image["source"].(map[string]any)
	if image["type"] != "image" || source["type"] != "base64" || source["media_type"] != "image/png" || source["data"] != "QUJD" {
		t.Fatalf("图片块内容不符: %v", image)
	}
	if blocks[2].(map[string]any)["type"] != "text" || blocks[2].(map[string]any)["text"] != "after" {
		t.Fatalf("末个文本块顺序或内容不符: %v", blocks[2])
	}
}

// 只有 file_id 的图片无法由网关解析：明确报错，而不是把 file_id 或空图送进上下文。
func TestResponsesToolResultBlocksRejectsImageWithoutURL(t *testing.T) {
	_, err := responsesToolResultBlocks([]any{
		map[string]any{"type": "input_image", "file_id": "file_123"},
	})
	if err == nil || !strings.Contains(err.Error(), "input_image") {
		t.Fatalf("缺少 image_url 的 input_image 应报错: %v", err)
	}
}

// input_file / 未知块只给有界占位文本：不得把 file_data 或 Base64 序列化进正文。
func TestResponsesToolResultBlocksKeepsMediaOutOfText(t *testing.T) {
	blocks, err := responsesToolResultBlocks([]any{
		map[string]any{"type": "input_file", "filename": "a.pdf", "file_data": "data:application/pdf;base64,QUJDREVGRw=="},
		map[string]any{"type": "unknown_part", "secret": "x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(blocks)
	if strings.Contains(string(encoded), "QUJDREVGRw") || strings.Contains(string(encoded), "file_data") || strings.Contains(string(encoded), "secret") {
		t.Fatalf("媒体/未知块内容不应进入文本: %s", encoded)
	}
	if !strings.Contains(string(encoded), "input_file") || !strings.Contains(string(encoded), "unknown_part") {
		t.Fatalf("应保留有界占位说明: %s", encoded)
	}
}

// 数组里直接放字符串的兼容输入必须保留：旧 functionCallOutputText 会保留两段，
// 新实现不能因为元素不是对象就静默丢掉。
func TestResponsesToolResultBlocksAcceptsStringArray(t *testing.T) {
	blocks, err := responsesToolResultBlocks([]any{"第一段结果", "第二段结果"})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("字符串数组应保留两段: %v", blocks)
	}
	if blocks[0].(map[string]any)["text"] != "第一段结果" || blocks[1].(map[string]any)["text"] != "第二段结果" {
		t.Fatalf("字符串数组内容丢失: %v", blocks)
	}
}

func TestResponsesToolResultBlocksMixedArray(t *testing.T) {
	blocks, err := responsesToolResultBlocks([]any{
		"说明文字",
		map[string]any{"type": "input_image", "image_url": "data:image/png;base64,QUJD"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 || blocks[0].(map[string]any)["type"] != "text" || blocks[1].(map[string]any)["type"] != "image" {
		t.Fatalf("混合数组应保留文本与图片顺序: %v", blocks)
	}
}

// 单对象形态（不是数组）同样要按内容块处理，不能把 image/file 对象 JSON 序列化。
func TestResponsesToolResultBlocksSingleObject(t *testing.T) {
	blocks, err := responsesToolResultBlocks(map[string]any{
		"type": "input_image", "image_url": "data:image/png;base64,QUJD",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "image" {
		t.Fatalf("单对象图片应转 image block: %v", blocks)
	}
	encoded, _ := json.Marshal(blocks)
	if strings.Contains(string(encoded), "input_image") || strings.Contains(string(encoded), "image_url") {
		t.Fatalf("单对象图片不应退化成 JSON 文本: %s", encoded)
	}

	fileBlocks, err := responsesToolResultBlocks(map[string]any{
		"type": "input_file", "file_data": "data:application/pdf;base64,QUJDREVGRw==",
	})
	if err != nil {
		t.Fatal(err)
	}
	fileEncoded, _ := json.Marshal(fileBlocks)
	if strings.Contains(string(fileEncoded), "QUJDREVGRw") || strings.Contains(string(fileEncoded), "file_data") {
		t.Fatalf("单对象文件不应泄露 Base64: %s", fileEncoded)
	}
	if !strings.Contains(string(fileEncoded), "input_file") {
		t.Fatalf("应保留有界占位说明: %s", fileEncoded)
	}
}

// 工具的业务对象也可能用 type 分类。沿实际输入转换链路确认业务字段与调用关联均未丢失。
func TestResponsesToolResultPreservesBusinessType(t *testing.T) {
	messages, err := convertResponsesInput([]any{
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "weather", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "call_1",
			"output": map[string]any{"type": "weather", "city": "北京", "temp": 28}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 {
		t.Fatalf("应有一条工具调用和一条工具结果: %v", messages)
	}
	results := messages[1].(map[string]any)["content"].([]any)
	if len(results) != 1 {
		t.Fatalf("工具结果数量不符: %v", results)
	}
	result := results[0].(map[string]any)
	if result["type"] != "tool_result" || result["tool_use_id"] != "call_1" {
		t.Fatalf("工具结果关联丢失: %v", result)
	}
	blocks := result["content"].([]any)
	if len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "text" {
		t.Fatalf("业务对象应保留为单个 JSON 文本块: %v", blocks)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(blocks[0].(map[string]any)["text"].(string)), &got); err != nil {
		t.Fatalf("业务对象未保留为 JSON: %v", err)
	}
	if got["type"] != "weather" || got["city"] != "北京" || got["temp"] != float64(28) {
		t.Fatalf("天气数据丢失: %v", got)
	}
}

func TestResponsesToolResultBusinessTextAndMedia(t *testing.T) {
	blocks, err := responsesToolResultBlocks(map[string]any{
		"type": "天气", "text": "晴", "temp": 28,
	})
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(blocks[0].(map[string]any)["text"].(string)), &data); err != nil ||
		data["type"] != "天气" || data["text"] != "晴" || data["temp"] != float64(28) {
		t.Fatalf("含 text 的业务数据应保留全部字段: %v", blocks)
	}

	for _, media := range []map[string]any{
		{"type": "unknown_file", "file_data": "synthetic-file"},
		{"type": "image", "data": "synthetic-image", "mimeType": "image/png"},
		{"type": "unknown_image", "image_url": "data:image/png;base64,synthetic-img"},
		{"file_data": "synthetic-file"},
	} {
		got, err := responsesToolResultBlocks(media)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(got)
		if strings.Contains(string(encoded), "synthetic-") || !strings.Contains(string(encoded), "不支持") {
			t.Fatalf("未识别的媒体应只输出占位提示: %s", encoded)
		}
	}
}

// 数组中的未知块只给简短提示，不能把嵌套对象、超长类型名或媒体数据展开为正文。
func TestResponsesToolResultBoundsUnknownPartType(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind any
	}{
		{"超长字符串", strings.Repeat("x", 4096) + "synthetic-tail"},
		{"多字节字符", strings.Repeat("图", 4096) + "synthetic-tail"},
		{"控制字符", "fake\nsynthetic-tail"},
		{"嵌套对象", map[string]any{"nested": "synthetic-tail"}},
		{"嵌套数组", []any{"synthetic-tail"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocks, err := responsesToolResultBlocks([]any{
				map[string]any{"type": tc.kind, "file_data": "synthetic-payload"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "text" {
				t.Fatal("未知块应生成一条提示")
			}
			text, _ := blocks[0].(map[string]any)["text"].(string)
			if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > 256 {
				t.Fatalf("占位提示应简短且编码有效，实际 %d 字节", len(text))
			}
			if strings.Contains(text, "synthetic-") {
				t.Fatal("占位提示泄露了类型尾部、嵌套数据或文件内容")
			}
		})
	}
}

// 没有 type 的普通对象保留旧 JSON 文本兜底（结构化工具输出）。
func TestResponsesToolResultBlocksPlainObjectFallback(t *testing.T) {
	blocks, err := responsesToolResultBlocks(map[string]any{"city": "台北", "temp": 28})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(blocks)
	if !strings.Contains(string(encoded), "台北") || !strings.Contains(string(encoded), "28") {
		t.Fatalf("普通对象应保留 JSON 文本兜底: %s", encoded)
	}
}

// Responses 的 input_tokens 必须并入缓存两系，并暴露 input_tokens_details：
// Codex 正是按 cached_tokens 判断上下文压缩时机的。
func TestResponsesUsageIncludesCacheTokens(t *testing.T) {
	usage := responsesUsage(map[string]any{
		"input_tokens":                float64(10),
		"output_tokens":               float64(5),
		"cache_read_input_tokens":     float64(3),
		"cache_creation_input_tokens": float64(2),
	})
	if usage["input_tokens"] != float64(15) || usage["total_tokens"] != float64(20) {
		t.Fatalf("input 应含缓存两系: %v", usage)
	}
	details, _ := usage["input_tokens_details"].(map[string]any)
	if details == nil || details["cached_tokens"] != float64(3) {
		t.Fatalf("应暴露 cached_tokens: %v", details)
	}
	if details["cache_write_tokens"] != float64(2) {
		t.Fatalf("应暴露 cache_write_tokens: %v", details)
	}
	// 无缓存时也要给出 details，保持字段形态稳定
	plain := responsesUsage(map[string]any{"input_tokens": float64(1), "output_tokens": float64(1)})
	if plain["input_tokens"] != float64(1) {
		t.Fatalf("无缓存时 input 不应被改动: %v", plain)
	}
}
