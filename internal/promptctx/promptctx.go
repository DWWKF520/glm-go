// Package promptctx — 上下文（提示词）长度的 token 估算
//
// glm2api 把 OpenAI 的结构化 messages 压平成一段纯文本提示词发送给 GLM Web API
// （见 translator.ConvertMessages），因此"上下文长度"就是这段文本的 token 数。
// 本包负责在没有 GLM 真实词表的情况下给出足够接近的估算值，用于：
//  1. 回填 OpenAI 响应的 usage 字段（此前是硬编码的 1/1/2）
//  2. 观测每次请求实际消耗的上下文规模，便于后续做截断/压缩决策
//
// 估算而非精确：GLM 的真实分词器不可用于本地调用，这里采用与主流 LLM 分词器
// 行为接近的经验公式，且刻意偏保守（宁多勿少）。

package promptctx

import (
	"math"
	"unicode"

	"github.com/bytedance/sonic"
)

const (
	// charsPerToken 非 CJK 字符折算 token 的比例。
	// 主流 LLM 分词器对英文文本的均值约为 4 字符/token。
	charsPerToken = 4.0
	// messageOverheadTokens 每条消息的固定开销，覆盖角色前缀（"User: "、"Assistant: "）
	// 以及消息之间的分隔换行。
	messageOverheadTokens = 4
)

// EstimateTokens 估算文本占用的 token 数。
//
// 估算规则（按 rune 遍历一次）：
//   - CJK 字符（中日韩汉字、假名、韩文、全角形式、中文标点）：每个字符约 1 token
//   - 其余字符：按空白切成片段，每段每 4 字符折算 1 token，不足 4 字符也算 1 token
//   - 空白字符本身不计数，视为与相邻片段同属一个 token
//
// 例：
//
//	EstimateTokens("你好世界")      == 4
//	EstimateTokens("hello world") == 4  （"hello"、"world" 各 2）
//	EstimateTokens("你好 hello")    == 4  （2 个汉字 + "hello" 2）
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	tokens := 0
	runLen := 0
	for _, r := range text {
		switch {
		case isCJK(r):
			tokens += flushRun(&runLen) + 1
		case unicode.IsSpace(r):
			tokens += flushRun(&runLen)
		default:
			runLen++
		}
	}
	tokens += flushRun(&runLen)
	return tokens
}

// flushRun 把累积的非 CJK 连续字符数折算成 token 数，并清零累积量。
func flushRun(runLen *int) int {
	if *runLen == 0 {
		return 0
	}
	n := int(math.Ceil(float64(*runLen) / charsPerToken))
	if n < 1 {
		n = 1
	}
	*runLen = 0
	return n
}

// isCJK 判断字符是否应按单个 token 计数。
// 覆盖韩文字母/音节、CJK 部首与中文标点、日文假名、CJK 基本区与扩展区、
// 兼容汉字与全角形式。 emoji 与常规西文标点不在范围内。
func isCJK(r rune) bool {
	return r >= 0x1100 && r <= 0x11FF || // 韩文字母
		r >= 0x2E80 && r <= 0x303F || // CJK 部首、中文标点（，。、）
		r >= 0x3040 && r <= 0x30FF || // 日文平假名、片假名
		r >= 0x3400 && r <= 0x4DBF || // CJK 扩展 A
		r >= 0x4E00 && r <= 0x9FFF || // CJK 基本区（常用汉字）
		r >= 0xA000 && r <= 0xA4CF || // 彝文音节
		r >= 0xAC00 && r <= 0xD7A3 || // 韩文音节
		r >= 0xF900 && r <= 0xFAFF || // CJK 兼容汉字
		r >= 0xFE30 && r <= 0xFE4F || // CJK 兼容形式
		r >= 0xFF01 && r <= 0xFF60 || // 全角 ASCII、全角标点
		r >= 0xFFE0 && r <= 0xFFE6 || // 全角符号
		r >= 0x20000 && r <= 0x3FFFF // CJK 扩展 B 及以后
}

// Usage OpenAI 兼容的 token 用量统计
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// EstimateUsage 估算一次请求的 token 用量。
// prompt 是发送给模型的完整提示词文本；completions 是模型产出的各部分内容
// （正文、推理内容等），它们的估算值会累加到 completion 侧。
func EstimateUsage(prompt string, completions ...string) Usage {
	usage := Usage{PromptTokens: EstimateTokens(prompt)}
	for _, c := range completions {
		usage.CompletionTokens += EstimateTokens(c)
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage
}

// ToMap 转换为 OpenAI 响应 usage 字段所需的 map
func (u Usage) ToMap() map[string]any {
	return map[string]any{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      u.TotalTokens,
	}
}

// EstimateGLMMessagesTokens 估算已转换成 GLM 格式的消息列表占用的 token 数。
//
// GLM 消息的 content 既可能是字符串，也可能是 []map[string]any / []any 形式的
// 多模态片段列表（此处只统计其中的 text 片段，图片等附件按其 URL 长度计入）。
// 每条含内容的消息额外计入 messageOverheadTokens 的角色前缀开销。
func EstimateGLMMessagesTokens(messages []map[string]any) int {
	total := 0
	for _, msg := range messages {
		counted := 0
		switch content := msg["content"].(type) {
		case string:
			counted += EstimateTokens(content)
		case []map[string]any:
			for _, item := range content {
				counted += countGLMContentItem(item)
			}
		case []any:
			for _, raw := range content {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				counted += countGLMContentItem(item)
			}
		}
		if counted > 0 {
			counted += messageOverheadTokens
		}
		total += counted
	}
	return total
}

// countGLMContentItem 统计单个 GLM content 片段的 token 数。
// 支持 type=text（text 字段）、type=image_url（按 URL 长度计）与已上传附件的
// file/image 引用字段。
func countGLMContentItem(item map[string]any) int {
	if text, ok := item["text"].(string); ok {
		return EstimateTokens(text)
	}
	if iu, ok := item["image_url"].(map[string]any); ok {
		if url, ok := iu["url"].(string); ok {
			return EstimateTokens(url)
		}
	}
	if url, ok := item["image_url"].(string); ok {
		return EstimateTokens(url)
	}
	if fileID, ok := item["file_id"].(string); ok {
		return EstimateTokens(fileID)
	}
	return 0
}

// EstimateJSONTokens 估算任意值序列化成 JSON 后的 token 数，用于工具调用参数等场景。
func EstimateJSONTokens(v any) int {
	if v == nil {
		return 0
	}
	data, err := sonic.MarshalString(v)
	if err != nil {
		return 0
	}
	return EstimateTokens(data)
}
