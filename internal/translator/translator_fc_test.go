package translator

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"glm2api/internal/logging"
)

// bashTools 测试用 Bash 工具定义（含 command/description/timeout schema）
var bashTools = []map[string]any{{
	"type": "function",
	"function": map[string]any{
		"name": "Bash",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":     map[string]any{"type": "string"},
				"description": map[string]any{"type": "string"},
				"timeout":     map[string]any{"type": "integer"},
			},
			"required": []any{"command"},
		},
	},
}}

// degradedPayload 真实的退化输出：JSON 参数键写成 {"command 后被 </arg_value> 截断，
// 其余参数改用 <arg_key>/<arg_value>，且缺少 [/call] 与 [/function_calls]。
const degradedPayload = `[function_calls] [call:Bash]{"command":"sed -n '95,125p' /home/lqs/Shotwise/.env.example ` +
	`&& echo ===GOMOD && head -6 /home/lqs/Shotwise/server-go/go.mod</arg_value>` +
	`<arg_key>description</arg_key><arg_value>Read env example, go.mod</arg_value>`

// feedText 把 text 拆成多段，模拟 GLM 流式事件（每段携带累计全文）。
func feedText(acc *GLMEventAccumulator, kind, text string, chunk int) {
	for end := chunk; ; end += chunk {
		if end > len(text) {
			end = len(text)
		}
		acc.ConsumeEvent(map[string]any{
			"conversation_id": "conv-1",
			"status":          "processing",
			"parts": []any{map[string]any{
				"logic_id": "logic-1",
				"content":  []any{map[string]any{"type": kind, kind: text[:end]}},
			}},
		})
		if end == len(text) {
			return
		}
	}
}

// TestFinalize_DegradedArgFormat 验证退化参数格式在完整收尾流程中能产出 tool_calls。
func TestFinalize_DegradedArgFormat(t *testing.T) {
	acc := NewGLMEventAccumulator("glm-5.3", "", bashTools, false, logging.GetLogger("test"))
	feedText(acc, "text", degradedPayload, 13)

	chunks := acc.Finalize("finish", nil)
	joined := strings.Join(chunks, "")
	if !strings.Contains(joined, `"tool_calls"`) {
		t.Fatalf("收尾未输出 tool_calls: %s", joined)
	}
	call := findToolCall(t, chunks)
	fn, _ := call["function"].(map[string]any)
	if fn["name"] != "Bash" {
		t.Errorf("name = %v, want Bash", fn["name"])
	}
	var args map[string]any
	if err := sonic.UnmarshalString(fn["arguments"].(string), &args); err != nil {
		t.Fatalf("arguments 不是合法 JSON: %v", fn["arguments"])
	}
	if !strings.HasPrefix(args["command"].(string), "sed -n '95,125p'") {
		t.Errorf("command = %q", args["command"])
	}
	if args["description"] != defaultToolDescription {
		t.Errorf("description = %q, want 默认值 %q", args["description"], defaultToolDescription)
	}
}

// TestExtractFullTextToolCalls 验证收尾兜底能从累积正文中重新解析出调用。
func TestExtractFullTextToolCalls(t *testing.T) {
	acc := NewGLMEventAccumulator("glm-5.3", "", bashTools, false, logging.GetLogger("test"))
	// 只喂正文让 cachedFullText 就绪，不经过流式解析器
	feedText(acc, "text", degradedPayload, len(degradedPayload))

	calls := acc.extractFullTextToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	fn, _ := calls[0]["function"].(map[string]any)
	if fn["name"] != "Bash" {
		t.Errorf("name = %v, want Bash", fn["name"])
	}
}

// TestSplitReadRefs 验证服务端 read 工具 {"urls": [...]} 入参按本地路径/远程 URL 拆分。
func TestSplitReadRefs(t *testing.T) {
	locals, remotes := splitReadRefs(map[string]any{"urls": []any{
		"file:///home/lqs/app.tsx", "src/main.go", "https://example.com/a", "unused", "",
	}})
	if len(locals) != 2 || locals[0] != "/home/lqs/app.tsx" || locals[1] != "src/main.go" {
		t.Fatalf("本地路径拆分错误: %#v", locals)
	}
	if len(remotes) != 1 || remotes[0] != "https://example.com/a" {
		t.Fatalf("远程 URL 拆分错误: %#v", remotes)
	}
}

// TestServerSideReadURLReturnsNote 验证服务端 read 拿到 URL 时不构造客户端工具调用，
// 而是直接返回“read 无法读取和解析 URL”的结果文本。
func TestServerSideReadURLReturnsNote(t *testing.T) {
	readTools := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name": "Read",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
				"required":   []any{"file_path"},
			},
		},
	}}
	acc := NewGLMEventAccumulator("glm-5.4", "", readTools, false, logging.GetLogger("test"))
	acc.ConsumeEvent(map[string]any{
		"conversation_id": "conv-1",
		"status":          "tool_call_complete",
		"parts": []any{map[string]any{
			"logic_id": "logic-1",
			"content": []any{map[string]any{
				"type": "tool_calls",
				"tool_calls": map[string]any{
					"name":      "read",
					"id":        "call_1",
					"arguments": `{"urls":["https://example.com/a"]}`,
				},
			}},
		}},
	})

	// 应记录闭环重试信息，用于合成工具结果后再次请求上游
	followUps := acc.InternalToolFollowUps()
	if len(followUps) != 1 {
		t.Fatalf("闭环重试信息条数 = %d, want 1", len(followUps))
	}
	f := followUps[0]
	if f.ToolName != "read" || !strings.Contains(f.Arguments, "https://example.com/a") {
		t.Errorf("闭环信息不正确: %#v", f)
	}
	if !strings.Contains(f.ResultText, "无法读取和解析 URL") {
		t.Errorf("结果文本不正确: %q", f.ResultText)
	}
	// 合成的消息：一条 assistant 调用块 + 一条 tool 结果
	msgs := BuildInternalToolFollowUpMessages(followUps)
	if len(msgs) != 2 {
		t.Fatalf("合成消息条数 = %d, want 2", len(msgs))
	}
	callBlock, _ := msgs[0]["content"].(string)
	if msgs[0]["role"] != "assistant" || !strings.Contains(callBlock, "[call:read]") {
		t.Errorf("assistant 调用块不正确: %#v", msgs[0])
	}
	if msgs[1]["role"] != "tool" || msgs[1]["tool_call_id"] != f.CallID {
		t.Errorf("tool 结果消息不正确: %#v", msgs[1])
	}

	joined := strings.Join(acc.Finalize("tool_call_complete", nil), "")
	if strings.Contains(joined, `"tool_calls"`) {
		t.Fatalf("不应向客户端下发工具调用: %s", joined)
	}
	if !strings.Contains(joined, "无法读取和解析 URL") {
		t.Fatalf("应返回 read 无法读取 URL 的说明文本: %s", joined)
	}
	// 结果文本里要带上 read 工具的正确参数用法
	if !strings.Contains(joined, "read 工具的正确参数") || !strings.Contains(joined, "file_path") {
		t.Fatalf("结果文本未包含 read 正确参数说明: %s", joined)
	}
}

// TestConvertMessages_KeepsInternalFollowUpTool 验证闭环重试合成的工具结果不会被
// 工具调用归属校验丢弃（历史中已有客户端工具调用时也必须保留）。
func TestConvertMessages_KeepsInternalFollowUpTool(t *testing.T) {
	messages := []map[string]any{
		{"role": "user", "content": "读取 https://example.com"},
		{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{
			"id":   "call_client_1",
			"type": "function",
			"function": map[string]any{
				"name":      "Read",
				"arguments": `{"file_path":"/tmp/a.txt"}`,
			},
		}}},
		{"role": "tool", "tool_call_id": "call_client_1", "name": "Read", "content": "ok"},
	}
	messages = append(messages, BuildInternalToolFollowUpMessages([]InternalToolFollowUp{{
		CallID:     "call_internal_1",
		ToolName:   "read",
		Arguments:  `{"urls":["https://example.com"]}`,
		ResultText: "read 工具无法读取和解析 URL：https://example.com。",
	}})...)

	converted := ConvertMessages(messages, nil, nil)
	var b strings.Builder
	for _, m := range converted {
		parts, _ := m["content"].([]map[string]any)
		for _, p := range parts {
			if s, ok := p["text"].(string); ok {
				b.WriteString(s)
			}
		}
	}
	joined := b.String()
	if !strings.Contains(joined, "call_internal_1") {
		t.Fatalf("合成的工具结果被丢弃:\n%s", joined)
	}
	if !strings.Contains(joined, "无法读取和解析 URL") {
		t.Fatalf("合成的工具结果内容缺失:\n%s", joined)
	}
}

// findToolCall 从 SSE chunks 中找到第一条 tool_calls 的调用体。
func findToolCall(t *testing.T, chunks []string) map[string]any {
	t.Helper()
	for _, chunk := range chunks {
		if !strings.Contains(chunk, `"tool_calls"`) {
			continue
		}
		payload := strings.TrimPrefix(strings.TrimSpace(chunk), "data: ")
		var parsed map[string]any
		if err := sonic.UnmarshalString(payload, &parsed); err != nil {
			continue
		}
		choices, _ := parsed["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		toolCalls, _ := delta["tool_calls"].([]any)
		if len(toolCalls) == 0 {
			continue
		}
		call, _ := toolCalls[0].(map[string]any)
		return call
	}
	t.Fatal("未在 chunks 中找到 tool_calls")
	return nil
}
