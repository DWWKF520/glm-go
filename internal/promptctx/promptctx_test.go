package promptctx

import "testing"

// TestEstimateTokensEmpty 空文本与纯空白文本计 0
func TestEstimateTokensEmpty(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Errorf("empty string: got %d, want 0", got)
	}
	if got := EstimateTokens("   \n\t\r"); got != 0 {
		t.Errorf("whitespace only: got %d, want 0", got)
	}
}

// TestEstimateTokens 覆盖中文、英文、数字标点、日文与混合场景
func TestEstimateTokens(t *testing.T) {
	cases := []struct {
		name string
		text string
		want int
	}{
		{name: "纯中文按字符计数", text: "你好世界", want: 4},
		{name: "单个汉字", text: "中", want: 1},
		{name: "英文单词", text: "hello", want: 2},
		{name: "多个英文单词", text: "hello world", want: 4},
		{name: "不足四字符也算一个 token", text: "hi", want: 1},
		{name: "中英文混合", text: "你好 hello", want: 4},
		{name: "中文标点计入 CJK", text: "你好，世界。", want: 6},
		{name: "日文假名按字符计数", text: "こんにちは", want: 5},
		{name: "数字按字符折算", text: "12345678", want: 2},
		{name: "换行分隔的片段分别折算", text: "ab\ncd", want: 2},
		{name: "工具调用块计入", text: "[function_calls]\n[call:Read]", want: 7},
		{
			name: "路径与 URL 混合",
			text: "读取 e:\\project\\src\\app.tsx 与 https://example.com/docs",
			want: 15,
		},
	}
	for _, c := range cases {
		if got := EstimateTokens(c.text); got != c.want {
			t.Errorf("%s: EstimateTokens(%q) = %d, want %d", c.name, c.text, got, c.want)
		}
	}
}

// TestEstimateTokensMultiline 多行提示词的估算应稳定，且随长度单调增长
func TestEstimateTokensMonotonic(t *testing.T) {
	base := "这是一段中文提示词"
	prev := EstimateTokens(base)
	for i := 0; i < 5; i++ {
		base += "追加的内容 abcdefgh"
		cur := EstimateTokens(base)
		if cur <= prev {
			t.Fatalf("token 数未随文本增长: prev=%d cur=%d", prev, cur)
		}
		prev = cur
	}
}

// TestEstimateUsage 验证 usage 的 prompt/completion 分别计数且 total 为二者之和
func TestEstimateUsage(t *testing.T) {
	u := EstimateUsage("你好", "hello", "世界")
	if u.PromptTokens != 2 {
		t.Errorf("PromptTokens = %d, want 2", u.PromptTokens)
	}
	if u.CompletionTokens != 4 {
		t.Errorf("CompletionTokens = %d, want 4", u.CompletionTokens)
	}
	if u.TotalTokens != 6 {
		t.Errorf("TotalTokens = %d, want 6", u.TotalTokens)
	}

	m := u.ToMap()
	if m["prompt_tokens"] != 2 || m["completion_tokens"] != 4 || m["total_tokens"] != 6 {
		t.Errorf("ToMap 结果不符: %v", m)
	}
}

// TestEstimateUsageNoCompletion 无产出时 completion 侧为 0
func TestEstimateUsageNoCompletion(t *testing.T) {
	u := EstimateUsage("你好")
	if u.CompletionTokens != 0 || u.TotalTokens != u.PromptTokens {
		t.Errorf("unexpected usage: %+v", u)
	}
}

// TestEstimateGLMMessagesTokens 验证 GLM 格式消息列表的估算（含附件引用与角色前缀开销）
func TestEstimateGLMMessagesTokens(t *testing.T) {
	// 单条约 12 个字符的英文短文 English text
	messages := []map[string]any{
		{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "hello world"}, // 4 tokens
			},
		},
	}
	want := 4 + messageOverheadTokens
	if got := EstimateGLMMessagesTokens(messages); got != want {
		t.Errorf("EstimateGLMMessagesTokens = %d, want %d", got, want)
	}

	// []any 形式的多片段：文本 + 图片引用
	messages2 := []map[string]any{
		{
			"role": "user",
			"content": []any{
				map[string]any{"type": "text", "text": "hello world"}, // 4
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
			},
		},
	}
	got2 := EstimateGLMMessagesTokens(messages2)
	if got2 <= want {
		t.Errorf("图片引用未被计入: got %d, want > %d", got2, want)
	}

	// 空 content 的消息不计任何 token
	if got := EstimateGLMMessagesTokens([]map[string]any{{"role": "user", "content": ""}}); got != 0 {
		t.Errorf("空 content 应为 0, got %d", got)
	}
}

// TestEstimateJSONTokens 工具调用参数的序列化估算
func TestEstimateJSONTokens(t *testing.T) {
	if got := EstimateJSONTokens(nil); got != 0 {
		t.Errorf("nil should be 0, got %d", got)
	}
	args := map[string]any{"file_path": "e:\\project\\src\\app.tsx"}
	if got := EstimateJSONTokens(args); got <= 0 {
		t.Errorf("EstimateJSONTokens = %d, want > 0", got)
	}
}
