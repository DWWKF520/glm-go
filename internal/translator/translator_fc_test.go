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

// TestAdaptServerSideReadTool 验证服务端 read 工具 {"urls": [...]} 参数
// 能按目标类型适配为客户端 Read(file_path) / Bash(command)。
func TestAdaptServerSideReadTool(t *testing.T) {
	available := map[string]bool{"Read": true, "Bash": true}

	// 本地文件路径 → Read.file_path
	got := adaptServerSideReadTool(map[string]any{"urls": []any{"file:///home/lqs/app.tsx"}}, available)
	readArgs, _ := got["Read"].(map[string]any)
	if readArgs == nil || readArgs["file_path"] != "/home/lqs/app.tsx" {
		t.Fatalf("本地路径适配失败: %#v", got)
	}

	// 远程 URL → Bash + curl
	got = adaptServerSideReadTool(map[string]any{"urls": []any{"https://example.com/a"}}, available)
	bashArgs, _ := got["Bash"].(map[string]any)
	cmd, _ := bashArgs["command"].(string)
	if !strings.Contains(cmd, "curl") || !strings.Contains(cmd, "https://example.com/a") {
		t.Fatalf("远程 URL 适配失败: %#v", got)
	}

	// 占位值/空列表 → 不适配（返回 nil，保持原行为）
	if got := adaptServerSideReadTool(map[string]any{"urls": []any{"unused"}}, available); got != nil {
		t.Fatalf("占位值应被丢弃: %#v", got)
	}
	if got := adaptServerSideReadTool(map[string]any{"urls": []any{}}, available); got != nil {
		t.Fatalf("空列表不应适配: %#v", got)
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
