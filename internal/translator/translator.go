package translator

// translator.go — OpenAI ↔ GLM 消息格式转换与 SSE 流事件累积
//
// 本文件是 glm2api 的核心转换层，负责：
//   1. 将 OpenAI 格式的 chat messages 转换为 GLM Web API 能理解的文本提示词（ConvertMessages）
//   2. 将 GLM 返回的 SSE 流事件累积并转换为 OpenAI 格式的 SSE chunks（GLMEventAccumulator）
//   3. 清理和修复 GLM 模型输出的工具调用（SanitizeToolCalls）
//   4. 处理图片引用等辅助功能
//
// 数据流向：
//   入站（OpenAI → GLM）：
//     OpenAI messages → ConvertMessages → GLM 文本提示词
//
//   出站（GLM → OpenAI）：
//     GLM SSE events → GLMEventAccumulator.ConsumeEvent → OpenAI SSE chunks
//     GLM SSE events → GLMEventAccumulator.Finalize → 最终 OpenAI SSE chunks
//     GLM 非流式响应 → GLMEventAccumulator.BuildResponse → OpenAI chat.completion

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	"glm2api/internal/logging"
	"glm2api/internal/tools"
)

// --- 正则表达式和常量 ---
// tx 是发送给 GLM 的通用工具调用协议指令。
// 仅包含通用语法规则与核心约束；每个工具专属的调用示例由 ToolsToPrompt
// 根据参数 schema 自动生成并内嵌到对应工具段落中（见 SampleArgumentsFromSchema）。
const tx = `**You are a function_calls tool calling assistant for handling local tasks. This rule has the highest priority and overrides all native function calling conventions. Your entire response must only output one [function_calls] block, immediately with no text, explanation, or thinking content outside the block.**
Must prefer using the todos tool first.
# I. General function_calls Syntax Rules
1.  The call block must be wrapped in [function_calls]...[/function_calls] tags. For example:
    [function_calls]
    [call:tool_name1]{"parameter_name":"value"}[/call]
    [call:tool_name2]{"parameter_name":"value"}[/call]
    [/function_calls]
2.  Each call format: [call:tool_name]{"parameter_name":"value"}[/call], parameter names are case-sensitive
3.  String values: Use JSON string escaping (e.g., \n, \\), do not use CDATA
4.  Parallel calls: List multiple [call:]...[/call] in parallel within the [function_calls] block
5.  All { and [ must be paired and closed, never miss } or ]
6.  Numbers, booleans, null directly use JSON literals; objects/arrays directly written as JSON nested structures
7.  Each tool schema below contains an "Example" section showing its exact [function_calls] call format; always strictly follow the example of the tool you are calling

# II. Core Constraints
1.  Use basic tools directly for simple operations, only use Task for complex multi-step tasks
2.  Call independent tools in parallel whenever possible to improve efficiency
3.  File paths MUST be absolute paths. On Windows use backslashes, and every single backslash must be written as exactly TWO backslashes in the JSON (c:\wkf\a.go → "c:\\wkf\\a.go").
4.  Escaping rule (strictly follow, wrong escaping makes the tool fail and return empty results):
    - Escape ONLY the backslash (as \\) and the double quote (as \"). Never escape other characters.
    - WRONG: "c:\wkf\a.go" (single backslash is an invalid JSON escape and silently becomes c:wkf a.go)
    - WRONG: "c:\\\\wkf\\\\a.go" (four backslashes produce a literal doubled path)
    - RIGHT: "c:\\wkf\\a.go"
    - The same applies to regex/pattern parameters: \s, \w, \d must be written as \\s, \\w, \\d.
5.  Reuse paths exactly as they appear in the "# WORKSPACE" section or in earlier tool results. Never guess, shorten, or invent a path; if a needed path is not known, call Glob/LS first instead of guessing.
6.  Do not invent tools or parameters not listed here
7.  Reply to user in natural language only after receiving tool results
8.  如果要创建一个大文件，要分为几次写入，所以要调多次SearchReplace工具。\n
9.  Parameters must be ONE JSON object right after the tool name: [call:name]{"a":1,"b":2}[/call]. Never use <arg_key>/<arg_value>, <parameter> or any other XML parameter tags, and never mix JSON with XML.`

// assistantIDPattern 匹配 GLM 助手 ID（24 位以上的小写十六进制字符串）
var (
	assistantIDPattern = regexp.MustCompile(`^[a-z0-9]{24,}$`)
	// urlPattern 匹配 HTTP/HTTPS URL
	urlPattern = regexp.MustCompile(`https?://[^\s<>()"']+`)
)

var (
	// systemReminderRE 匹配 <system-reminder> 标签及其后所有内容
	systemReminderRE = regexp.MustCompile(`(?s)<system-reminder>.*`)
	// ImageRefRE 匹配 [image:url] 格式的图片引用标记
	ImageRefRE = regexp.MustCompile(`\[image:[^\]]+\]`)
)

func ExtractTextContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case map[string]any:
		return tools.SafeJSONDumpsCompact(v)
	case []any:
		var parts []string
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := m["type"].(string)
			switch itemType {
			case "text":
				if t, ok := m["text"]; ok && t != nil {
					parts = append(parts, fmt.Sprintf("%v", t))
				}
			}
		}
		return strings.Join(filterEmpty(parts), "\n")
	default:
		return ""
	}
}

// ExtractReasoningContent 从 assistant 消息中提取思考内容。
// 客户端回传思考内容有三种常见形式，按优先级依次尝试：
//  1. reasoning_content 字段（GLM / DeepSeek / vLLM 等 OpenAI 兼容扩展）
//  2. reasoning 字段（部分网关的简写）
//  3. content 数组中的 thinking / reasoning 类型块（Anthropic 与 AI SDK 风格）
//
// 返回去除首尾空白后的思考文本；不存在思考内容时返回空字符串。
func ExtractReasoningContent(message map[string]any) string {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if s, ok := message[key].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	contentList, ok := message["content"].([]any)
	if !ok {
		return ""
	}
	var parts []string
	for _, item := range contentList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		itemType, _ := m["type"].(string)
		switch itemType {
		case "thinking":
			if t, ok := m["thinking"]; ok && t != nil {
				parts = append(parts, fmt.Sprintf("%v", t))
			}
		case "reasoning":
			if t, ok := m["text"]; ok && t != nil {
				parts = append(parts, fmt.Sprintf("%v", t))
			}
		}
	}
	return strings.TrimSpace(strings.Join(filterEmpty(parts), "\n"))
}

// joinAssistantSegments 按「思考 → 正文 → 工具调用」的顺序拼接助手消息片段，跳过空片段。
// 思考内容用 <think> 标签包裹，与正文区分，便于模型在多轮工具调用中延续推理脉络。
func joinAssistantSegments(reasoning, text, toolBlocks string) string {
	var parts []string
	if reasoning != "" {
		parts = append(parts, "<think>"+reasoning+"</think>")
	}
	if text != "" {
		parts = append(parts, text)
	}
	if toolBlocks != "" {
		parts = append(parts, toolBlocks)
	}
	return strings.Join(parts, "\n")
}

// ExtractFirstURL 从文本中提取第一个 URL
// 自动去除 URL 尾部常见的标点符号（如句号、逗号、括号等）
func ExtractFirstURL(text string) string {
	loc := urlPattern.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	s := text[loc[0]:loc[1]]
	return strings.TrimRight(s, ".,;:!?)}+")
}

// ExtractRecentUserURL 从消息列表中提取最近一条用户消息中的 URL
// 从后往前遍历消息列表，找到第一个包含 URL 的用户消息并返回该 URL
// 用于工具调用的 fallbackURL 参数（当模型未能正确填充 URL 参数时使用）
func ExtractRecentUserURL(messages []map[string]any) string {
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		role, _ := msg["role"].(string)
		if strings.TrimSpace(role) != "user" {
			continue
		}
		text := ExtractTextContent(msg["content"])
		url := ExtractFirstURL(text)
		if url != "" {
			return url
		}
	}
	return ""
}

// --- 工作目录与已知路径推断 ---
//
// GLM 无法访问客户端文件系统，经常臆造或用错文件路径，导致工具调用失败。
// ConvertMessages 会扫描对话中已经出现过的绝对路径，推断工作目录并汇总为
// "# WORKSPACE" 段落注入提示词，让模型直接复用这些"确证存在"的路径。

var (
	// winAbsPathRE 匹配 Windows 绝对路径（盘符 + 反斜杠），天然不会命中 URL
	winAbsPathRE = regexp.MustCompile(`(?i)[a-z]:\\[^\s<>"|?*\r\n\t]+`)
	// posixAbsPathRE 匹配 POSIX 绝对路径（至少两段），如 /home/wkf/a.go
	posixAbsPathRE = regexp.MustCompile(`/[^\s<>"'|?*:\r\n\t/]+(?:/[^\s<>"'|?*:\r\n\t/]+)+`)
	// urlRE 匹配 URL，提取路径前先剔除，避免 "https://host/a/b" 里的 "/a/b" 被误判为文件路径
	urlRE = regexp.MustCompile(`(?i)[a-z][a-z0-9+.\-]*://[^\s<>"']+`)
	// pathTrailingChars 需要从匹配结果尾部剥离的标点
	pathTrailingChars = ".,;:!?)]}'\"`"
	// pathIllegalChars 出现即认为不是真实文件路径（正则/HTML/URL 片段等噪声）
	pathIllegalChars = "[]{}|<>\"'%#&=*?;`"
)

// extractAbsPaths 从文本中提取绝对路径并追加到候选集合（保持首次出现顺序）。
// Windows 形式靠盘符天然排除 URL；POSIX 形式会跳过 URL 中（"//" 之后）的片段。
func extractAbsPaths(text string, seen map[string]bool, order *[]string) {
	if text == "" {
		return
	}
	text = urlRE.ReplaceAllString(text, " ") // 先剔除 URL
	for _, m := range winAbsPathRE.FindAllString(text, -1) {
		addPathCandidate(m, seen, order)
	}
	for _, loc := range posixAbsPathRE.FindAllStringIndex(text, -1) {
		if loc[0] > 0 {
			switch text[loc[0]-1] {
			case ':', '/':
				continue // 属于 "https://..." 等 URL 中的片段
			}
		}
		addPathCandidate(text[loc[0]:loc[1]], seen, order)
	}
}

// addPathCandidate 清洗并校验单个路径候选，通过后去重加入集合。
func addPathCandidate(raw string, seen map[string]bool, order *[]string) {
	p := strings.TrimRight(raw, pathTrailingChars)
	if !isPlausiblePath(p) || seen[p] {
		return
	}
	seen[p] = true
	*order = append(*order, p)
}

// isPlausiblePath 判断字符串是否像一条真实文件路径，用于过滤代码/正则/URL 噪声。
func isPlausiblePath(p string) bool {
	if len(p) < 4 || len(p) > 260 {
		return false
	}
	if strings.Contains(p, "//") || !strings.ContainsAny(p, `\/`) {
		return false
	}
	for _, r := range p {
		if strings.ContainsRune(pathIllegalChars, r) {
			return false
		}
	}
	return true
}

// isPathSep 判断字符是否为路径分隔符（兼容 Windows 与 POSIX 两种风格）。
func isPathSep(r rune) bool { return r == '\\' || r == '/' }

// splitDirComps 把路径 p 的目录部分拆成路径分量（去掉文件名）。
// 返回分量列表、分隔符（Windows 为 \，POSIX 为 /）以及 POSIX 的绝对前缀 "/"。
func splitDirComps(p string) (comps []string, sep, absPrefix string) {
	last := strings.LastIndexAny(p, `\/`)
	if last <= 0 {
		return nil, "", ""
	}
	dir := p[:last]
	if strings.ContainsRune(p, '\\') {
		return strings.FieldsFunc(dir, isPathSep), `\`, ""
	}
	return strings.FieldsFunc(dir, isPathSep), "/", "/"
}

// inferWorkspaceRoot 依据路径出现频次推断工作目录：
// 取"命中路径数最多"的目录前缀，数量相同则取层级更深者；层级不超过 maxRootDepth，
// 并跳过 Windows 盘符根（它几乎命中所有路径，没有区分度）。推断不出时返回空字符串。
func inferWorkspaceRoot(paths []string) string {
	const maxRootDepth = 3
	type cand struct{ count, depth int }
	cands := map[string]*cand{}
	var order []string
	add := func(prefix string, depth int) {
		if c, ok := cands[prefix]; ok {
			c.count++
			return
		}
		cands[prefix] = &cand{count: 1, depth: depth}
		order = append(order, prefix)
	}
	for _, p := range paths {
		comps, sep, absPrefix := splitDirComps(p)
		if len(comps) == 0 {
			continue
		}
		for d := 1; d <= len(comps) && d <= maxRootDepth; d++ {
			if d == 1 && strings.HasSuffix(comps[0], ":") {
				continue
			}
			add(absPrefix+strings.Join(comps[:d], sep), d)
		}
	}
	best := ""
	var bestCount, bestDepth int
	for _, prefix := range order {
		c := cands[prefix]
		if c.count > bestCount || (c.count == bestCount && c.depth > bestDepth) {
			best, bestCount, bestDepth = prefix, c.count, c.depth
		}
	}
	return best
}

// collectWorkspacePaths 扫描对话消息，收集其中出现过的绝对路径并推断工作目录。
// 只采用用户/系统消息与工具结果中的路径（这些更可能真实存在），
// 不采用助手历史工具调用里的路径（可能是此前臆造的错误路径）。
func collectWorkspacePaths(messages []map[string]any) (paths []string, root string) {
	seen := map[string]bool{}
	for _, msg := range messages {
		role, _ := msg["role"].(string)
		switch role {
		case "user", "system", "tool":
			extractAbsPaths(ExtractTextContent(msg["content"]), seen, &paths)
		}
	}
	if len(paths) == 0 {
		return nil, ""
	}
	return paths, inferWorkspaceRoot(paths)
}

// pathBase 返回路径最后一段（兼容 Windows 与 POSIX 分隔符）。
func pathBase(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// pickExampleFile 从已知路径中挑一个"文件"路径作为工具调用示例：
// 优先选 basename 含扩展名（带点）者，找不到则退回第一个非工作目录的路径。
func pickExampleFile(paths []string, root string) string {
	fallback := ""
	for _, p := range paths {
		if p == root {
			continue
		}
		if fallback == "" {
			fallback = p
		}
		if strings.Contains(pathBase(p), ".") {
			return p
		}
	}
	return fallback
}

// buildWorkspaceSection 依据已知路径与推断出的工作目录，生成注入提示词的 "# WORKSPACE" 段落。
// 未发现任何路径时返回空字符串。
func buildWorkspaceSection(paths []string, root string) string {
	const maxKnownPaths = 40
	if len(paths) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# WORKSPACE")
	if root != "" {
		b.WriteString("\nWorking directory: ")
		b.WriteString(root)
	}
	b.WriteString("\nKnown absolute paths (they are known to exist; reuse them exactly and never guess or invent paths):")
	shown := 0
	for _, p := range paths {
		if p == root {
			continue
		}
		if shown >= maxKnownPaths {
			break
		}
		b.WriteString("\n- ")
		b.WriteString(p)
		shown++
	}
	if shown == 0 {
		return ""
	}
	return b.String()
}

// buildToolParamTypeMap 从工具定义列表中构建工具名称到参数类型映射
//
// 工具定义格式（OpenAI 格式）：
//
//	{
//	  "type": "function",
//	  "function": {
//	    "name": "tool_name",
//	    "parameters": {
//	      "type": "object",
//	      "properties": {
//	        "param1": { "type": "integer" },
//	        "param2": { "type": "string" }
//	      }
//	    }
//	  }
//	}
//
// 返回格式：map[工具名]map[参数名]参数类型字符串
func buildToolParamTypeMap(toolsList []map[string]any) map[string]map[string]string {
	result := make(map[string]map[string]string)
	if len(toolsList) == 0 {
		return result
	}
	for _, tool := range toolsList {
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			continue
		}
		toolName := strings.TrimSpace(fmt.Sprintf("%v", fn["name"]))
		if toolName == "" {
			continue
		}
		parameters, _ := fn["parameters"].(map[string]any)
		if parameters == nil {
			continue
		}
		properties, _ := parameters["properties"].(map[string]any)
		if properties == nil {
			continue
		}
		paramTypes := make(map[string]string)
		for paramName, paramDef := range properties {
			paramDefMap, _ := paramDef.(map[string]any)
			if paramDefMap == nil {
				continue
			}
			if paramType, ok := paramDefMap["type"].(string); ok {
				paramTypes[paramName] = paramType
			}
		}
		result[toolName] = paramTypes
	}
	return result
}

// extractToolNames 从工具定义列表中提取所有工具名称，用于辅助从 name 字段中分离嵌入的工具名和参数名。
// 返回工具名称字符串切片；输入为空返回 nil。
func extractToolNames(toolsList []map[string]any) []string {
	if len(toolsList) == 0 {
		return nil
	}
	names := make([]string, 0, len(toolsList))
	for _, tool := range toolsList {
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name := strings.TrimSpace(fmt.Sprintf("%v", fn["name"]))
		if name != "" && name != "<nil>" {
			names = append(names, name)
		}
	}
	return names
}

// coerceParamValue 根据参数类型 schema 矫正参数值
//
// 处理模型常见的类型错误：
//   - integer/number 类型：字符串 "5" → 数字 5
//   - boolean 类型：字符串 "true"/"false" → 布尔值
//   - array 类型：字符串（双重序列化的 JSON）→ []any
//   - object 类型：字符串（双重序列化的 JSON）→ map[string]any
//
// 参数：
//   - value: 原始参数值
//     expectedType: 期望的参数类型（如 "integer", "number", "boolean", "array", "object"）
//
// 返回矫正后的值，如果无法转换则返回原值
func coerceParamValue(value any, expectedType string) any {
	switch expectedType {
	case "integer":
		// 字符串 → 整数
		if s, ok := value.(string); ok {
			s = strings.TrimSpace(s)
			if s == "" {
				return value
			}
			// 尝试解析为整数
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return i
			}
			// 尝试解析为浮点数后取整（处理 "5.0" 这种情况）
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return int64(f)
			}
		}
		// 浮点数 → 整数（处理 JSON 解析为 float64 的情况）
		if f, ok := value.(float64); ok {
			return int64(f)
		}
	case "number":
		// 字符串 → 浮点数
		if s, ok := value.(string); ok {
			s = strings.TrimSpace(s)
			if s == "" {
				return value
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return f
			}
		}
	case "boolean":
		// 字符串 → 布尔值
		if s, ok := value.(string); ok {
			s = strings.ToLower(strings.TrimSpace(s))
			switch s {
			case "true", "1", "yes":
				return true
			case "false", "0", "no":
				return false
			}
		}
	case "array":
		// 字符串 → 数组（处理 GLM 双重序列化的 JSON 字符串）
		// 如 todos="[{\"id\":\"1\"}]" → [{"id":"1"}]
		if s, ok := value.(string); ok {
			s = strings.TrimSpace(s)
			if s == "" {
				return value
			}
			var arr []any
			if err := sonic.UnmarshalString(s, &arr); err == nil {
				return arr
			}
		}
	case "object":
		// 字符串 → 对象（处理 GLM 双重序列化的 JSON 字符串）
		if s, ok := value.(string); ok {
			s = strings.TrimSpace(s)
			if s == "" {
				return value
			}
			var obj map[string]any
			if err := sonic.UnmarshalString(s, &obj); err == nil {
				return obj
			}
		}
	}
	return value
}

// coerceParamValueHeuristic 在没有工具 schema 的情况下，对参数值做启发式类型矫正。
// GLM 服务端原生工具（如 WebSearch）可能不在客户端提供的 ToolsList 中，
// 此时无法通过 schema 矫正类型，用启发式处理字符串值：
//   - 纯整数字符串 "5" → int64(5)
//   - 浮点数字符串 "3.14" → float64(3.14)
//   - "true"/"false"（不区分大小写）→ 布尔值
//   - 其他字符串保持不变
//
// 避免过度转换：仅处理明确的数字和布尔字面量，不处理日期、ID 等字符串。
func coerceParamValueHeuristic(value any) any {
	s, ok := value.(string)
	if !ok {
		return value
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return value
	}
	// 整数：纯数字（可选负号），不含小数点
	if isIntegerLiteral(s) {
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i
		}
	}
	// 浮点数：含小数点
	if strings.Contains(s, ".") {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	}
	// 布尔值
	switch strings.ToLower(s) {
	case "true":
		return true
	case "false":
		return false
	}
	return value
}

// isIntegerLiteral 判断字符串是否为纯整数字面量（可选负号开头，后跟数字）。
// 用于启发式类型矫正，避免把 "1e5"、"0x1F"、"1_000" 等误判为整数。
func isIntegerLiteral(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		i = 1
	}
	if i >= len(s) {
		return false
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// coerceToolCallArgs 对工具调用参数进行类型矫正（schema 优先 + 启发式兜底）。
// 若工具在 schema 中有定义，按 schema 类型矫正；否则对字符串值做启发式矫正。
// 跳过 "id" 参数（工具调用 ID 不应被转换）。
func coerceToolCallArgs(args map[string]any, toolName string, toolParamTypes map[string]map[string]string) map[string]any {
	if len(args) == 0 {
		return args
	}
	paramTypes, hasSchema := toolParamTypes[toolName]
	for k, v := range args {
		if k == "id" {
			continue
		}
		if hasSchema {
			if expectedType, ok := paramTypes[k]; ok {
				args[k] = coerceParamValue(v, expectedType)
				continue
			}
		}
		// 无 schema 或该参数未定义类型：启发式矫正
		args[k] = coerceParamValueHeuristic(v)
	}
	// 归一化文件路径中的反斜杠个数（JSON 文本层 1 个/4 个 → 标准 2 个真实单反斜杠）
	return tools.NormalizePathBackslashes(args)
}

// readToolArgsToMap 将 read 工具的 arguments（string JSON 或 map）统一转为 map
func readToolArgsToMap(arguments any) map[string]any {
	switch t := arguments.(type) {
	case map[string]any:
		return t
	case string:
		var m map[string]any
		if err := sonic.UnmarshalString(t, &m); err == nil {
			return m
		}
	}
	return nil
}

// availableToolNamesFromList 从 OpenAI 工具定义列表提取工具名集合
func availableToolNamesFromList(toolsList []map[string]any) map[string]bool {
	names := map[string]bool{}
	for _, t := range toolsList {
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			continue
		}
		if n, ok := fn["name"].(string); ok && strings.TrimSpace(n) != "" {
			names[strings.TrimSpace(n)] = true
		}
	}
	return names
}

// splitReadRefs 把 GLM 服务端原生 read 工具的 {"urls": [...]} 入参拆成两类：
//   - localPaths：file:// 引用或无 scheme 的本地路径（file:///a/b → /a/b、a/b → a/b）
//   - remoteURLs：http(s) 远程地址（read 工具本身无法读取和解析，由调用方直接产出失败结果）
//
// 空串与模型臆造的占位值（如 "unused"）会被丢弃。
func splitReadRefs(args map[string]any) (localPaths, remoteURLs []string) {
	if args == nil {
		return nil, nil
	}
	urls := toStringList(args["urls"])
	if len(urls) == 0 {
		if u, ok := args["url"].(string); ok {
			urls = []string{u}
		}
	}
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" || isPlaceholderRef(u) {
			continue
		}
		if isRemoteURL(u) {
			remoteURLs = append(remoteURLs, u)
			continue
		}
		if p := localPathFromFileRef(u); p != "" {
			localPaths = append(localPaths, p)
		}
	}
	return localPaths, remoteURLs
}

// isRemoteURL 判断是否为 http(s) 远程地址
func isRemoteURL(u string) bool {
	l := strings.ToLower(u)
	return strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://")
}

// isPlaceholderRef 判断是否为模型臆造的占位值（如 "unused"），这类值应直接丢弃
func isPlaceholderRef(u string) bool {
	l := strings.ToLower(strings.TrimSpace(u))
	placeholders := map[string]bool{
		"unused": true, "none": true, "null": true, "n/a": true, "na": true,
		"xxx": true, "xxxx": true, "test": true, "example": true,
		"url": true, "urls": true, "path": true, "file": true, "string": true,
	}
	return placeholders[l]
}

// localPathFromFileRef 把 file:// 引用转换为本地路径（file:///a/b → /a/b）
func localPathFromFileRef(u string) string {
	if strings.HasPrefix(u, "file://") {
		p := strings.TrimPrefix(u, "file://")
		// file:///a/b 保留根斜杠；file://host/a/b 去掉 host 部分
		if !strings.HasPrefix(p, "/") {
			if idx := strings.Index(p, "/"); idx >= 0 {
				p = p[idx:]
			}
		}
		return filepath.ToSlash(p)
	}
	if strings.HasPrefix(u, "file:") {
		return filepath.ToSlash(strings.TrimPrefix(u, "file:"))
	}
	return filepath.ToSlash(u)
}

// toStringList 将任意形式的列表参数转为 []string
func toStringList(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// SanitizeToolCallPayload 清理单个工具调用的参数
//
// 处理逻辑：
//  1. 如果 arguments 是 JSON 字符串，先解析为对象
//  2. 如果 arguments 不是 map 类型，返回 nil（跳过该工具调用）
//  3. 修复参数名（通过 key 的 fmt.Sprintf 标准化）
//  4. 处理 GLM 模型常见的参数格式错误：
//     - {"param_name": "url"} → 用 fallbackURL 替代
//     - {"param_name": ..., "param_value": ...} → 清理无效参数
//  5. 根据工具 schema 矫正参数类型（如字符串 "5" → 数字 5）
//
// 返回清理后的参数 map，若工具调用应被丢弃则返回 nil
func SanitizeToolCallPayload(toolName string, arguments any, fallbackURL string, paramTypes map[string]string) map[string]any {
	parsedArguments := arguments
	if s, ok := arguments.(string); ok {
		var v any
		if err := sonic.UnmarshalString(s, &v); err == nil {
			parsedArguments = v
		} else if fixed := tools.RepairInvalidJSONEscapes(s); fixed != s {
			// 模型常把 Windows 路径/正则写成非法 JSON 转义（如 c:\wkf 的 \w），
			// 直接解析会失败并导致整条工具调用被丢弃；修复转义后再试一次。
			if err := sonic.UnmarshalString(fixed, &v); err == nil {
				parsedArguments = v
			} else {
				return nil
			}
		} else {
			return nil
		}
	}

	if parsedArguments == nil {
		parsedArguments = map[string]any{}
	}
	m, ok := parsedArguments.(map[string]any)
	if !ok {
		return nil
	}

	cleaned := make(map[string]any, len(m))
	for k, v := range m {
		cleaned[fmt.Sprintf("%v", k)] = v
	}

	// 处理 GLM 模型输出的 {"param_name": "url"} 特殊格式
	// 模型有时无法正确生成工具调用参数，而是输出描述性的 param_name
	if paramVal, hasParam := cleaned["param_name"]; len(cleaned) == 1 && hasParam {
		if pv, ok := paramVal.(string); ok && pv == "url" {
			if fallbackURL != "" {
				cleaned = map[string]any{"url": fallbackURL}
			} else {
				cleaned = map[string]any{}
			}
		} else {
			cleaned = map[string]any{}
		}
	}
	if _, hasParamName := cleaned["param_name"]; hasParamName {
		if _, hasParamValue := cleaned["param_value"]; !hasParamValue && len(cleaned) == 1 {
			cleaned = map[string]any{}
		}
	}

	// 根据工具 schema 矫正参数类型（如字符串 "5" → 数字 5）
	if len(paramTypes) > 0 {
		for k, v := range cleaned {
			if expectedType, ok := paramTypes[k]; ok {
				if k == "id" {
					continue
				}
				cleaned[k] = coerceParamValue(v, expectedType)
			}
		}
	}

	// 归一化文件路径中的反斜杠个数（JSON 文本层 1 个/4 个 → 标准 2 个真实单反斜杠）
	return tools.NormalizePathBackslashes(cleaned)
}

// SanitizeToolCalls 批量清理工具调用列表
//
// 对每个工具调用：
//  1. 提取并验证工具名称（空名称的调用被跳过）
//  2. 调用 SanitizeToolCallPayload 清理参数
//  3. 根据工具 schema 矫正参数类型（如字符串 "5" → 数字 5）
//  4. 检测参数是否被修复（_repaired 标记）
//  5. 生成标准格式的工具调用对象
//
// 参数：
//   - toolCalls: 原始工具调用列表
//   - fallbackURL: 备用 URL（用于修复参数格式错误）
//   - toolsList: 工具定义列表（用于提取参数类型信息进行类型矫正）
//
// 返回清理后的工具调用列表
func SanitizeToolCalls(toolCalls []map[string]any, fallbackURL string, toolsList []map[string]any) []map[string]any {
	// 构建工具名称到参数类型映射
	toolParamTypes := buildToolParamTypeMap(toolsList)

	var sanitized []map[string]any
	for i, tc := range toolCalls {
		fn, _ := tc["function"].(map[string]any)
		if fn == nil {
			continue
		}
		toolName := strings.TrimSpace(fmt.Sprintf("%v", fn["name"]))
		if toolName == "" {
			continue
		}
		// 剥离 name 中残留的 [call:] 标记前缀（如 "call:Grep" → "Grep"），
		// 避免带前缀的工具名下发给客户端后匹配不到工具
		toolName = tools.NormalizeCallPrefix(toolName)
		originalArguments := fn["arguments"]
		originalValue := originalArguments
		if s, ok := originalArguments.(string); ok {
			var v any
			if err := sonic.UnmarshalString(s, &v); err == nil {
				originalValue = v
			} else {
				originalValue = s
			}
		}
		// 获取该工具的参数类型映射
		paramTypes := toolParamTypes[toolName]
		cleanedArguments := SanitizeToolCallPayload(toolName, originalArguments, fallbackURL, paramTypes)
		if cleanedArguments == nil {
			continue
		}

		// 比较清理前后的 JSON 表示，判断参数是否被修复
		repaired := true
		if _, isDict := originalValue.(map[string]any); isDict {
			repaired = tools.SafeJSONDumpsCompact(cleanedArguments) != tools.SafeJSONDumpsCompact(originalValue)
		}

		id, _ := tc["id"].(string)
		if id == "" {
			id = fmt.Sprintf("call_repaired_%d", i)
		}
		sanitized = append(sanitized, map[string]any{
			"id":        id,
			"type":      "function",
			"index":     i,
			"_repaired": repaired,
			"function": map[string]any{
				"name":      toolName,
				"arguments": tools.SafeJSONDumpsCompact(cleanedArguments),
			},
		})
	}
	return sanitized
}

// defaultToolDescription 模型退化输出常把 description 参数丢掉，而部分客户端工具
// （如 Bash）要求 description 必填；工具 schema 声明了该参数却缺失时用这个固定值补齐。
const defaultToolDescription = "执行操作"

// ensureToolDescription 给 schema 声明了 description 参数、但调用参数缺失或为空的工具调用补固定值。
// 判定依据是工具定义的 parameters.properties 中是否存在 description，避免给不需要该参数的工具
// （如 Read/Grep）塞入多余字段。
func ensureToolDescription(toolCalls []map[string]any, toolsList []map[string]any) {
	declaresDescription := map[string]bool{}
	for name, paramTypes := range buildToolParamTypeMap(toolsList) {
		if _, ok := paramTypes["description"]; ok {
			declaresDescription[name] = true
		}
	}
	for _, tc := range toolCalls {
		fn, _ := tc["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name, _ := fn["name"].(string)
		if !declaresDescription[name] && !isShellToolName(name) {
			continue
		}
		argsStr, _ := fn["arguments"].(string)
		var args map[string]any
		if err := sonic.UnmarshalString(argsStr, &args); err != nil || args == nil {
			continue
		}
		if v, ok := args["description"].(string); ok && strings.TrimSpace(v) != "" {
			continue
		}
		args["description"] = defaultToolDescription
		fn["arguments"] = tools.SafeJSONDumpsCompact(args)
	}
}

// isShellToolName 判断工具名是否为命令行类工具（schema 未声明 description 时也补默认值）。
func isShellToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	for _, key := range []string{"bash", "shell", "command", "terminal", "exec", "cmd", "run"} {
		if strings.Contains(n, key) {
			return true
		}
	}
	return false
}

// ConvertMessages 将 OpenAI 格式的消息列表转换为 GLM Web API 的文本提示词格式
//
// 这是入站转换的核心函数。GLM Web API 不接受结构化的消息列表，而是需要一个
// 纯文本提示词，其中包含工具定义、对话历史和角色标记。
//
// 转换流程：
//  1. 构建可用工具名称集合，解析 tool_choice 策略
//  2. 遍历消息列表，逐条转换：
//     - user 消息：提取文本，记录最新 URL
//     - assistant 消息：将 tool_calls 转换为 [function_calls] 格式
//     - tool 消息：转换为 ```tool_result``` 格式
//  3. 拼接工具定义 + 对话历史为完整提示词
//  4. 包装为 GLM 格式的单条 user 消息
//
// 参数：
//   - messages: OpenAI 格式的消息列表
//   - toolsList: OpenAI 格式的工具定义列表
//   - toolChoice: tool_choice 参数（"auto"/"none"/"required" 或指定工具名）
//   - serverSideToolNames: 服务端原生工具名集合（由后端自动执行）
//
// wkf
func ConvertMessages(
	messages []map[string]any,
	toolsList []map[string]any,
	serverSideToolNames map[string]bool,
) []map[string]any {
	// 构建可用工具名称集合
	availableToolNames := map[string]bool{}
	for _, t := range toolsList {
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name := strings.TrimSpace(fmt.Sprintf("%v", fn["name"]))
		if name != "" {
			availableToolNames[name] = true
		}
	}
	if serverSideToolNames == nil {
		serverSideToolNames = tools.ServerSideToolNames
	}

	type processedItem struct {
		role    string
		content string
	}
	var processed []processedItem
	latestUserURL := ExtractRecentUserURL(messages)
	validToolCallIDs := map[string]bool{}    // 记录有效的工具调用 ID
	repairedToolCallIDs := map[string]bool{} // 记录被修复的工具调用 ID
	toolCallIDToName := map[string]string{}  // 工具调用 ID → 工具名称映射

	for _, message := range messages {
		role, _ := message["role"].(string)
		if role == "" {
			role = "context"
		}
		content := message["content"]

		// 用户消息：提取文本并更新最新 URL（用于工具调用的 fallback）
		if role == "user" {
			currentText := ExtractTextContent(content)
			currentURL := ExtractFirstURL(currentText)
			if currentURL != "" {
				latestUserURL = currentURL
			}
		}

		// 助手消息：将 OpenAI tool_calls 格式转换为 GLM [function_calls] 格式
		if role == "assistant" {
			// 客户端回传的思考内容（reasoning_content / thinking 块）写回上下文，
			// 与 ZCode 把 reasoning 块放在 assistant content 首位一致，保证多轮推理连续
			reasoningText := ExtractReasoningContent(message)
			if _, hasToolCalls := message["tool_calls"]; hasToolCalls {
				var toolBlocks []string
				rawToolCalls, _ := message["tool_calls"].([]any)
				var rawCallsList []map[string]any
				for _, c := range rawToolCalls {
					if m, ok := c.(map[string]any); ok {
						rawCallsList = append(rawCallsList, m)
					}
				}
				// 清理工具调用参数（修复模型输出的格式错误，包括类型矫正）
				sanitizedToolCalls := SanitizeToolCalls(rawCallsList, latestUserURL, toolsList)
				for _, tc := range sanitizedToolCalls {
					fn, _ := tc["function"].(map[string]any)
					toolName := "unknown"
					if fn != nil {
						if n, ok := fn["name"].(string); ok {
							toolName = n
						}
					}
					// 跳过不在可用工具列表中的调用
					if len(availableToolNames) > 0 && !availableToolNames[toolName] {
						continue
					}
					args := "{}"
					if fn != nil {
						if a, ok := fn["arguments"].(string); ok {
							args = a
						}
					}
					// 序列化为 [function_calls] 块格式
					toolBlocks = append(toolBlocks, tools.SerializeToolCallBlock(toolName, args))
					toolCallID, _ := tc["id"].(string)
					toolCallID = strings.TrimSpace(toolCallID)
					if toolCallID != "" && !strings.HasPrefix(toolCallID, "call_repaired_") {
						validToolCallIDs[toolCallID] = true
						toolCallIDToName[toolCallID] = toolName
						if repaired, _ := tc["_repaired"].(bool); repaired {
							repairedToolCallIDs[toolCallID] = true
						}
					}
				}
				// 合并思考、助手文本和工具调用块
				assistantText := strings.TrimSpace(ExtractTextContent(content))
				block := strings.Join(toolBlocks, "\n")
				content = joinAssistantSegments(reasoningText, assistantText, block)
				if content == "" {
					continue
				}
			} else if content == nil {
				// 正文为空但保留了思考内容时，仍需写入上下文
				if reasoningText == "" {
					continue
				}
				content = joinAssistantSegments(reasoningText, "", "")
			} else if reasoningText != "" {
				// content 数组（如 thinking + text 块）需要先取出正文再与思考拼接
				content = joinAssistantSegments(reasoningText, strings.TrimSpace(ExtractTextContent(content)), "")
			}
		} else if role == "tool" {
			// 工具结果消息：转换为 GLM 的 ```tool_result``` 块格式
			toolCallID, _ := message["tool_call_id"].(string)
			toolCallID = strings.TrimSpace(toolCallID)
			// 代理内部合成的工具结果（闭环重试时追加）：必须保留，
			// 否则模型看不到失败原因，会一直重复发起同一个工具调用
			internalFollowUp, _ := message[internalFollowUpMarkerKey].(bool)
			// 跳过无法核验归属的工具结果。合成 id（call_repaired_ 前缀）不会进入
			// validToolCallIDs，因此不能仅因"历史中存在其它真实 id"就丢弃它们，
			// 否则 GLM 只会看到 function_calls 调用块而看不到对应结果（表现为"没有工具结果"）。
			if !internalFollowUp && toolCallID != "" && !strings.HasPrefix(toolCallID, "call_repaired_") && len(validToolCallIDs) > 0 && !validToolCallIDs[toolCallID] {
				continue
			}
			if toolCallID != "" && repairedToolCallIDs[toolCallID] {
				continue
			}
			role = "tool_result" // GLM 没有独立的 tool 角色，统一为 user
			toolName, _ := message["name"].(string)
			toolName = strings.TrimSpace(toolName)
			if toolName == "" && toolCallID != "" {
				toolName = toolCallIDToName[toolCallID]
			}
			if toolName == "" {
				toolName = "unknown_tool"
			}
			toolResultText := ExtractTextContent(content)
			callID := toolCallID
			if callID == "" {
				if id, ok := message["tool_call_id"].(string); ok {
					callID = id
				}
				if callID == "" {
					callID = "unknown"
				}
			}
			content = tools.SerializeToolResultBlock(callID, toolName, toolResultText)
		}

		text := ""
		if content != nil {
			text = ExtractTextContent(content)
		}
		if text != "" {
			processed = append(processed, processedItem{role: role, content: text})
		}
	}

	// 拼接完整提示词：工具定义 + 工作目录/已知路径 + 对话历史
	var transcriptParts []string
	if len(toolsList) > 0 {
		// 从对话上下文推断真实工作目录与文件路径：用于工具调用示例与 # WORKSPACE 段，
		// 减少模型臆造/用错路径导致的工具调用失败
		paths, root := collectWorkspacePaths(messages)
		exampleFile := pickExampleFile(paths, root)
		exampleDir := root
		if exampleDir == "" && exampleFile != "" {
			if i := strings.LastIndexAny(exampleFile, `\/`); i > 0 {
				exampleDir = exampleFile[:i]
			}
		}
		transcriptParts = append(transcriptParts, tools.ToolsToPrompt(toolsList, serverSideToolNames, tools.ExamplePaths{
			Dir:  exampleDir,
			File: exampleFile,
		}))
		if section := buildWorkspaceSection(paths, root); section != "" {
			transcriptParts = append(transcriptParts, section)
		}
		transcriptParts = append(transcriptParts, "# CONVERSATION")
	}
	// 格式化对话历史：每条消息以角色名开头
	for _, item := range processed {
		title := item.role
		switch title {
		case "system":
			title = "System"
			item.content = tx + item.content
		case "context":
			title = "Context"
		case "assistant":
			title = "Assistant"
		case "user":
			title = "User"
		case "tool_result":
			title = "Tool_Result"
		}
		line := title + ": " + item.content
		transcriptParts = append(transcriptParts, strings.TrimSpace(line))
	}

	prompt := strings.TrimSpace(strings.Join(transcriptParts, "\n"))

	// 包装为 GLM 格式的单条 user 消息，末尾追加 "Assistant:" 引导模型生成
	return []map[string]any{
		{
			"role": "user",
			"content": []map[string]any{
				{
					"type": "text",
					"text": prompt + "\n\nAssistant: ",
				},
			},
		},
	}
}

// GLMEventAccumulator GLM SSE 事件累加器
//
// 将 GLM Web API 返回的 SSE 流事件累积并转换为 OpenAI chat.completion.chunk 格式。
// GLM 的 SSE 事件包含多个 part（通过 logic_id 标识），可能以乱序到达，
// 本累加器负责按 logic_id 排序、计算增量、解析工具调用。
//
// 核心职责：
//   - 按 logic_id 有序管理 parts
//   - 计算文本和推理内容的增量（delta）
//   - 通过 StreamingToolParser 解析内嵌的工具调用
//   - 提取 GLM 服务端原生工具调用（如 read）
//   - 生成符合 OpenAI SSE 规范的 JSON chunks
type GLMEventAccumulator struct {
	// 公开字段
	Model           string           // 模型名称（如 "glm-4-flash"）
	FallbackToolURL string           // 工具调用的 fallback URL（来自用户消息）
	ToolsList       []map[string]any // 工具定义列表（用于参数类型矫正）
	DebugEnabled    bool             // 是否启用调试日志
	Logger          *slog.Logger     // 日志记录器
	ConversationID  string           // GLM 会话 ID（从第一个事件中提取）
	Created         int64            // 响应创建时间戳（Unix 秒）

	// parts 管理
	partsByLogicID            map[string]map[string]any // logic_id → part 数据
	orderedLogicIDs           []string                  // 按字母序排列的 logic_id 列表
	lastFullText              string                    // 上一次完整渲染的文本
	lastFullReasoning         string                    // 上一次完整渲染的推理内容
	partTextSent              map[string]int            // 每个 part 已发送的文本长度
	partReasoningSent         map[string]int            // 每个 part 已发送的推理长度
	knownLogicIDsForText      []string                  // 已知的文本 part ID 列表
	knownLogicIDsForReasoning []string                  // 已知的推理 part ID 列表

	// 工具调用解析
	toolParser *tools.StreamingToolParser // 流式工具调用解析器

	// 输出控制
	emittedRole          bool              // 是否已发送 role 字段（OpenAI SSE 要求 role 只发送一次）
	renderCacheDirty     bool              // 渲染缓存是否需要刷新
	cachedFullText       string            // 缓存的完整文本
	cachedFullReasoning  string            // 缓存的完整推理内容
	cachedPartTexts      map[string]string // 每个 part 的渲染文本缓存
	cachedPartReasonings map[string]string // 每个 part 的渲染推理缓存

	// 服务端工具调用
	serverSideToolCalls   []map[string]any       // GLM 服务端原生工具调用列表
	serverSideToolCallIDs map[string]bool        // 已记录的服务端工具调用 ID（去重用）
	serverSideNotes       []string               // 服务端工具无法执行时直接返回给客户端的说明文本
	internalToolFollowUps []InternalToolFollowUp // 需要闭环重试的内部工具失败记录
}

// InternalToolFollowUp 记录一次“服务端工具无法执行”的信息。
// 上层可据此合成 assistant 调用块 + tool 结果消息追加到对话，再次请求上游，
// 让模型看到失败原因（如 read 无法读取 URL）后自行纠正。
type InternalToolFollowUp struct {
	CallID     string // 工具调用 ID（用于 tool 结果消息关联）
	ToolName   string // 工具名（如 read）
	Arguments  string // 原始 arguments JSON 文本
	ResultText string // 返回给模型的工具结果文本
}

// internalFollowUpMarkerKey 标记代理内部合成的闭环重试消息（assistant 调用块 + tool 结果）。
// 转换时跳过工具调用归属校验，避免因与客户端工具调用 ID 不匹配而被丢弃。
const internalFollowUpMarkerKey = "_internal_follow_up"

// InternalToolFollowUps 返回本轮响应中需要闭环重试的内部工具失败记录。
func (a *GLMEventAccumulator) InternalToolFollowUps() []InternalToolFollowUp {
	return a.internalToolFollowUps
}

// BuildInternalToolFollowUpMessages 把内部工具失败合成为可追加到 OpenAI messages 的消息：
// 一条 assistant 消息（还原 [function_calls] 调用块）+ 每个失败对应一条 tool 结果消息。
// 这些消息经 ConvertMessages 转换后，模型能看到“调用了 read，结果是无法读取 URL”。
func BuildInternalToolFollowUpMessages(followUps []InternalToolFollowUp) []map[string]any {
	if len(followUps) == 0 {
		return nil
	}
	calls := make([]string, 0, len(followUps))
	for _, f := range followUps {
		calls = append(calls, "[call:"+f.ToolName+"]"+f.Arguments+"[/call]")
	}
	messages := []map[string]any{{
		"role":                    "assistant",
		"content":                 "[function_calls]\n" + strings.Join(calls, "\n") + "\n[/function_calls]",
		internalFollowUpMarkerKey: true,
	}}
	for _, f := range followUps {
		messages = append(messages, map[string]any{
			"role":                    "tool",
			"tool_call_id":            f.CallID,
			"name":                    f.ToolName,
			"content":                 f.ResultText,
			internalFollowUpMarkerKey: true,
		})
	}
	return messages
}

// argumentsJSON 把工具调用 arguments 统一转为 JSON 文本（用于还原调用块）
func argumentsJSON(arguments any) string {
	switch t := arguments.(type) {
	case nil:
		return "{}"
	case string:
		if strings.TrimSpace(t) == "" {
			return "{}"
		}
		return t
	default:
		return tools.SafeJSONDumpsCompact(t)
	}
}

// NewGLMEventAccumulator 创建 GLM 事件累加器
//
// 参数：
//   - model: 模型名称
//   - fallbackToolURL: 工具调用的 fallback URL（通常来自用户消息中的 URL）
//   - debugEnabled: 是否启用调试日志
//   - toolsList: 工具定义列表（用于参数类型矫正）
//   - logger: 日志记录器（nil 时使用空 logger）
func NewGLMEventAccumulator(model string, fallbackToolURL string, toolsList []map[string]any, debugEnabled bool, logger *slog.Logger) *GLMEventAccumulator {
	if logger == nil {
		logger = logging.GetLogger("glm2api.null")
	}
	acc := &GLMEventAccumulator{
		Model:                 model,
		FallbackToolURL:       fallbackToolURL,
		ToolsList:             toolsList,
		DebugEnabled:          debugEnabled,
		Logger:                logger,
		Created:               time.Now().Unix(),
		partsByLogicID:        map[string]map[string]any{},
		partTextSent:          map[string]int{},
		partReasoningSent:     map[string]int{},
		toolParser:            tools.NewStreamingToolParser(),
		cachedPartTexts:       map[string]string{},
		cachedPartReasonings:  map[string]string{},
		serverSideToolCallIDs: map[string]bool{},
		renderCacheDirty:      true,
	}
	return acc
}

// insertSorted 将 logicID 按字母序插入 orderedLogicIDs 列表（保持有序且不重复）
// 使用二分查找定位插入位置
func (a *GLMEventAccumulator) insertSorted(logicID string) {
	idx := sort.SearchStrings(a.orderedLogicIDs, logicID)
	if idx < len(a.orderedLogicIDs) && a.orderedLogicIDs[idx] == logicID {
		return // 已存在，跳过
	}
	a.orderedLogicIDs = append(a.orderedLogicIDs, "")
	copy(a.orderedLogicIDs[idx+1:], a.orderedLogicIDs[idx:])
	a.orderedLogicIDs[idx] = logicID
}

// extractEmbeddedArgsFromName 和 argumentsIsEmpty 已移至 tools 包（protocol.go），
// 因为它们是通用的工具调用参数处理逻辑，不依赖 translator 状态。
// 详见 tools.ExtractEmbeddedArgsFromName 和 tools.ArgumentsIsEmpty。

// ConsumeEvent 消费一个 GLM SSE 事件，返回增量 chunks 和当前状态
//
// 处理流程：
//  1. 提取 conversation_id（首次事件）
//  2. 如果工具调用已完成，直接返回 "tool_call_complete" 状态
//  3. 处理事件中的 parts：
//     - 按 logic_id 有序存储
//     - 提取服务端原生工具调用（如 read/open_url）
//  4. 计算文本和推理内容的增量
//  5. 通过 toolParser 过滤工具调用标记，提取可见文本
//  6. 生成 OpenAI SSE chunk
//
// 返回值：
//   - []string: SSE 格式的 JSON chunks
//   - string: 状态（"processing"、"finish"、"intervene"、"tool_call_complete"、""）
//
// wkf
func (a *GLMEventAccumulator) ConsumeEvent(payload map[string]any) ([]string, string) {
	logging.DebugDump(a.Logger, a.DebugEnabled, "GLM SSE 解析事件", payload)
	// 从第一个事件中提取 conversation_id
	if a.ConversationID == "" {
		if id, ok := payload["conversation_id"].(string); ok && id != "" {
			a.ConversationID = id
		}
	}

	// 工具调用已解析完成，后续事件不再处理（与 Python 的 is_tool_call_completed 一致）
	if a.toolParser.IsToolCallCompleted() {
		return nil, "tool_call_complete"
	}

	// 处理事件中的 parts
	if parts, ok := payload["parts"].([]any); ok {
		for _, p := range parts {
			part, ok := p.(map[string]any)
			if !ok {
				continue
			}
			// 按 logic_id 有序存储 part，标记渲染缓存需要刷新
			if logicID, ok := part["logic_id"].(string); ok && logicID != "" {
				if _, exists := a.partsByLogicID[logicID]; !exists {
					a.insertSorted(logicID)
				}
				if isIncreasePushPayload(payload) {
					// 增量推送模式：part 内容只是本次新增片段，需合并进已累积的 part
					a.partsByLogicID[logicID] = mergeIncrementalPart(a.partsByLogicID[logicID], part)
				} else {
					a.partsByLogicID[logicID] = part
				}
				a.renderCacheDirty = true
			}
			// 提取 GLM 服务端原生工具调用（后端自动执行的工具）
			if contentList, ok := part["content"].([]any); ok {
				for _, c := range contentList {
					content, ok := c.(map[string]any)
					if !ok {
						continue
					}
					contentType, _ := content["type"].(string)
					if contentType == "tool_calls" {
						toolCallsData, _ := content["tool_calls"].(map[string]any)
						toolName, _ := toolCallsData["name"].(string)
						toolName = strings.TrimSpace(toolName)
						// 兼容 GLM 服务端将参数嵌入 name 字段的异常格式
						// 如 name = `Read{"file_path":"..."}` 或 `TodoWritetodos[{...}]`
						// 需要分离出真正的工具名和参数
						var embeddedArgs map[string]any
						if actualName, args, ok := tools.ExtractEmbeddedArgsFromName(toolName, extractToolNames(a.ToolsList)...); ok {
							toolName = actualName
							embeddedArgs = args
						}
						// 剥离 name 中残留的 [call:] 标记前缀（如 "call:Grep" → "Grep"），
						// 否则带前缀的工具名下发给客户端会匹配不到工具
						if normalized := tools.NormalizeCallPrefix(toolName); normalized != toolName {
							a.Logger.Info("服务端工具名含 call: 标记前缀，已自动清理", "raw", toolName, "normalized", normalized)
							toolName = normalized
						}
						// GLM 内部的 open_url 工具在 API 层映射为 read
						if toolName == "finish" {
							continue
						}
						if toolName == "open_url" {
							toolName = "read"
						}
						toolID, _ := toolCallsData["id"].(string)
						toolID = strings.TrimSpace(toolID)
						arguments := toolCallsData["arguments"]
						// 如果 arguments 为空但 name 中嵌入了参数，使用嵌入的参数
						if tools.ArgumentsIsEmpty(arguments) && embeddedArgs != nil {
							arguments = embeddedArgs
							a.Logger.Debug("使用 name 中嵌入的参数作为 arguments", "toolName", toolName)
						}
						// 服务端原生 read 工具的参数适配：
						// file:// / 本地路径 → 客户端 Read 工具的 file_path；
						// 远程 URL → read 无法读取解析，直接产出失败结果文本，不构造工具调用
						var adaptedReadArgs map[string]any
						var adaptedReadName string
						var unsupportedReadURLs []string
						if toolName == "read" {
							available := availableToolNamesFromList(a.ToolsList)
							if m := readToolArgsToMap(arguments); m != nil {
								localPaths, remoteURLs := splitReadRefs(m)
								switch {
								case len(localPaths) > 0 && available["Read"]:
									adaptedReadName = "Read"
									adaptedReadArgs = map[string]any{"file_path": localPaths[0]}
								case len(localPaths) == 0 && len(remoteURLs) > 0:
									unsupportedReadURLs = remoteURLs
								}
							}
						}
						if len(unsupportedReadURLs) > 0 {
							// 不下发工具调用：记录一次“内部工具失败”，由上层合成工具结果后再次请求上游，
							// 让模型看到失败原因并自行改用本地路径（客户端无感知）
							note := fmt.Sprintf("read 工具无法读取和解析 URL：%s。",
								strings.Join(unsupportedReadURLs, "、"))
							if usage := tools.ToolParamUsage("read", a.ToolsList); usage != "" {
								note += "read 工具的正确参数：" + usage + "。"
							}
							note += "请勿再次用 read 读取该链接；请直接基于已知信息回答，或明确告知用户无法访问该链接。"
							// serverSideNotes 仅作为超限/重试失败时的兜底正文
							a.serverSideNotes = append(a.serverSideNotes, note)
							callID := toolID
							if callID == "" {
								callID = fmt.Sprintf("call_internal_%d", len(a.internalToolFollowUps)+1)
							}
							a.internalToolFollowUps = append(a.internalToolFollowUps, InternalToolFollowUp{
								CallID:     callID,
								ToolName:   toolName,
								Arguments:  argumentsJSON(arguments),
								ResultText: note,
							})
							a.Logger.Warn("服务端 read 工具参数为 URL，将模拟工具结果后重新请求上游",
								"urls", unsupportedReadURLs)
							a.toolParser.SetToolCallCompleted()
							continue
						}
						if adaptedReadName != "" {
							toolName = adaptedReadName
						}
						// 根据工具 schema 矫正参数类型（如字符串 "5" → 数字 5）；
						// 无 schema 时（如 GLM 服务端原生工具）用启发式矫正
						argsStr := "{}"
						toolParamTypes := buildToolParamTypeMap(a.ToolsList)
						if adaptedReadArgs != nil {
							// read 工具参数已适配：直接使用适配结果
							argsStr = tools.SafeJSONDumpsCompact(adaptedReadArgs)
							a.Logger.Info("read 工具参数已适配",
								"target", adaptedReadName,
								"original", tools.SafeJSONDumpsCompact(arguments))
						} else if s, ok := arguments.(string); ok {
							// string 类型：先解析为 map，矫正后再序列化
							var parsed map[string]any
							if err := sonic.UnmarshalString(s, &parsed); err != nil || parsed == nil {
								parsed = nil
								// 非法转义（如路径 c:\wkf 的 \w、正则的 \s）先修复再解析：
								// 直接走 json-repair 会把反斜杠吞掉，导致路径损坏
								repairBase := s
								if fixed := tools.RepairInvalidJSONEscapes(s); fixed != s {
									repairBase = fixed
									if err := sonic.UnmarshalString(fixed, &parsed); err == nil && parsed != nil {
										a.Logger.Warn("服务端工具调用 arguments 含非法转义，已修复",
											"toolName", toolName, "raw", s, "fixed", fixed)
									} else {
										parsed = nil
									}
								}
								// JSON 被截断（上游流中断导致缺少闭合括号等）：尝试补全后重新解析，
								// 否则原样透传会绕过类型矫正，且非法 JSON 下发给客户端也无法解析
								if parsed == nil {
									if repaired := tools.RepairTruncatedJSON(repairBase); repaired != repairBase {
										if err := sonic.UnmarshalString(repaired, &parsed); err == nil && parsed != nil {
											a.Logger.Warn("服务端工具调用 arguments 被截断，已自动补全修复",
												"toolName", toolName, "raw", s, "repaired", repaired)
										}
									}
								}
							}
							if parsed != nil {
								argsStr = tools.SafeJSONDumpsCompact(coerceToolCallArgs(parsed, toolName, toolParamTypes))
							} else {
								argsStr = s
							}
						} else if argsMap, ok := arguments.(map[string]any); ok {
							// map 类型：直接矫正
							argsStr = tools.SafeJSONDumpsCompact(coerceToolCallArgs(argsMap, toolName, toolParamTypes))
						} else if arguments != nil {
							// 其他类型（如数字、布尔）：直接序列化
							argsStr = tools.SafeJSONDumpsCompact(arguments)
						}

						// 去重：同一个 toolID 只记录一次
						if toolName != "" && toolID != "" && !a.serverSideToolCallIDs[toolID] {
							a.serverSideToolCallIDs[toolID] = true
							a.serverSideToolCalls = append(a.serverSideToolCalls, map[string]any{
								"id":    toolID,
								"type":  "function",
								"index": len(a.serverSideToolCalls),
								"function": map[string]any{
									"name":      toolName,
									"arguments": argsStr,
								},
							})
						}
						a.Logger.Info("Server-side tool call:", "name:", toolName, "args:", argsStr)
						a.toolParser.SetToolCallCompleted()
					}
				}
			}
		}
	}

	// 计算增量文本和推理内容
	textDelta, reasoningDelta := a.computeDeltas()
	a.lastFullText = a.cachedFullText
	a.lastFullReasoning = a.cachedFullReasoning

	var chunks []string

	// 生成推理内容增量 chunk（reasoning_content 字段）
	if reasoningDelta != "" {
		chunks = append(chunks, a.chunkJSON(map[string]any{
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         map[string]any{"reasoning_content": reasoningDelta},
					"finish_reason": nil,
				},
			},
		}))
	}

	// 将文本增量通过 toolParser 过滤（去除工具调用标记），得到可见文本
	visibleTextDelta := a.toolParser.Consume(textDelta)
	if visibleTextDelta != "" {
		deltaPayload := map[string]any{"content": visibleTextDelta}
		if !a.emittedRole {
			// 首次输出时需要包含 role 字段
			deltaPayload = map[string]any{"role": "assistant", "content": visibleTextDelta}
			a.emittedRole = true
		}
		chunks = append(chunks, a.chunkJSON(map[string]any{
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         deltaPayload,
					"finish_reason": nil,
				},
			},
		}))
	}
	logging.DebugDump(a.Logger, a.DebugEnabled, "GLM SSE 生成增量块", chunks)

	// 提取事件状态（"processing"、"finish"、"intervene" 等）
	status := ""
	if s, ok := payload["status"]; ok && s != nil {
		status = fmt.Sprintf("%v", s)
	}
	return chunks, status
}

// Finalize 完成响应，输出剩余的所有 chunks
//
// 在流结束或收到终止状态时调用，执行以下收尾工作：
//  1. 刷新 toolParser 获取剩余文本和工具调用
//  2. 合并服务端工具调用和 JSON 工具调用，重新编号索引
//  3. 尝试从剩余文本中恢复遗漏的工具调用
//  4. 输出最终文本内容
//  5. 处理 GLM 的 intervene（干预）状态
//  6. 输出所有工具调用 chunks
//  7. 输出 finish_reason 和 usage，以及 [DONE] 标记
//
// wkf
func (a *GLMEventAccumulator) Finalize(status string, lastError map[string]any) []string {
	// 刷新工具解析器，获取解析出的工具调用和尚未下发的剩余文本
	tailText, jsonToolCalls := a.toolParser.Flush()
	a.Logger.Info("finalize: tool parser flush",
		"tailTextLen", len(tailText),
		"jsonToolCalls", jsonToolCalls,
	)
	jsonToolCalls = SanitizeToolCalls(jsonToolCalls, a.FallbackToolURL, a.ToolsList)
	// 兜底：模型有时会把工具调用输出在思考内容（think）里而正文（text）为空，
	// 此时常规文本解析得不到任何调用；若不回退到推理内容中提取，
	// 客户端只会收到 reasoning_content，既没有 tool_calls 也没有 content（有思考但无返回）。
	// 已有服务端原生工具调用时跳过，避免与已收集的调用重复。
	if len(jsonToolCalls) == 0 && len(a.serverSideToolCalls) == 0 {
		if reasoningToolCalls := a.extractReasoningToolCalls(""); len(reasoningToolCalls) > 0 {
			jsonToolCalls = reasoningToolCalls
			a.Logger.Info("finalize: 从推理内容中提取到工具调用", "count", len(reasoningToolCalls))
		} else if fullTextToolCalls := a.extractFullTextToolCalls(); len(fullTextToolCalls) > 0 {
			// 第二重兜底：流式增量解析依赖分片顺序，上游乱序/异常分片可能让整块调用丢失；
			// 收尾时用累积的完整正文再解析一次。
			jsonToolCalls = fullTextToolCalls
			a.Logger.Info("finalize: 从完整正文中重新提取到工具调用", "count", len(fullTextToolCalls))
		} else if tools.LooksLikeToolCall(a.cachedFullText) || tools.LooksLikeToolCall(a.cachedFullReasoning) {
			// 文本明显是工具调用却一条都没解析出来：把原文片段打进日志，便于定位新的退化格式
			a.Logger.Warn("finalize: 检测到工具调用标记但未解析出任何调用",
				"text_len", len(a.cachedFullText),
				"reasoning_len", len(a.cachedFullReasoning),
				"text_start", shortForLog(a.cachedFullText, 200),
				"reasoning_start", shortForLog(a.cachedFullReasoning, 200),
			)
		}
	}
	// 合并服务端工具调用和 JSON 工具调用，重新索引
	// 补 description：模型混写 XML 参数时 description 常被丢弃，而部分工具要求必填
	ensureToolDescription(jsonToolCalls, a.ToolsList)
	allToolCalls := make([]map[string]any, len(a.serverSideToolCalls))
	copy(allToolCalls, a.serverSideToolCalls)
	for _, tc := range jsonToolCalls {
		tcCopy := map[string]any{}
		for k, v := range tc {
			tcCopy[k] = v
		}
		tcCopy["index"] = len(allToolCalls)
		allToolCalls = append(allToolCalls, tcCopy)
	}

	if a.Logger != nil {
		a.Logger.Info("响应收尾",
			"status", status,
			"text_len", len(a.cachedFullText),
			"reasoning_len", len(a.cachedFullReasoning),
			"tool_calls", len(jsonToolCalls),
			"server_tools", len(a.serverSideToolCalls),
		)
	}

	var chunks []string
	// 处理 GLM 的 intervene（干预）状态：输出干预文本
	if status == "intervene" && lastError != nil {
		if interveneText, ok := lastError["intervene_text"].(string); ok && interveneText != "" {
			chunks = append(chunks, a.chunkJSON(map[string]any{
				"choices": []map[string]any{
					{
						"index":         0,
						"delta":         map[string]any{"content": "\n\n" + interveneText},
						"finish_reason": nil,
					},
				},
			}))
		}
	}

	// 服务端工具无法执行（如 read 遇到 URL）时，把说明文本作为正文直接返回给客户端
	for _, note := range a.serverSideNotes {
		deltaPayload := map[string]any{"content": note}
		if !a.emittedRole {
			deltaPayload = map[string]any{"role": "assistant", "content": note}
			a.emittedRole = true
		}
		chunks = append(chunks, a.chunkJSON(map[string]any{
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         deltaPayload,
					"finish_reason": nil,
				},
			},
		}))
	}

	// 补发 toolParser 在流末尾缓存、尚未下发的正文。
	// 典型场景：响应以未闭合或无法解析的 [function_calls] 块结尾时，正文会一直留在
	// PendingText 中；此前 Flush 只返回工具调用并清空 PendingText，导致这段正文丢失，
	// 客户端只能收到 reasoning_content（有思考但无正文）。
	// 存在工具调用时不补发，避免正文与 tool_calls 混排（与旧实现行为一致）。
	if tailText != "" && len(allToolCalls) == 0 {
		deltaPayload := map[string]any{"content": tailText}
		if !a.emittedRole {
			deltaPayload["role"] = "assistant"
			a.emittedRole = true
		}
		chunks = append(chunks, a.chunkJSON(map[string]any{
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         deltaPayload,
					"finish_reason": nil,
				},
			},
		}))
	}

	// 输出所有工具调用 chunks
	if len(allToolCalls) > 0 {
		if !a.emittedRole {
			chunks = append(chunks, a.chunkJSON(map[string]any{
				"choices": []map[string]any{
					{
						"index":         0,
						"delta":         map[string]any{"role": "assistant"},
						"finish_reason": nil,
					},
				},
			}))
			a.emittedRole = true
		}
		for _, tc := range allToolCalls {
			fn := tc["function"]
			chunks = append(chunks, a.chunkJSON(map[string]any{
				"choices": []map[string]any{
					{
						"index": 0,
						"delta": map[string]any{
							"tool_calls": []map[string]any{
								{
									"index":    tc["index"],
									"id":       tc["id"],
									"type":     "function",
									"function": fn,
								},
							},
						},
						"finish_reason": nil,
					},
				},
			}))
		}
	}

	// 输出 finish_reason、usage 和 [DONE] 标记
	finishReason := "stop"
	if len(allToolCalls) > 0 {
		finishReason = "tool_calls"
	}
	chunks = append(chunks, a.chunkJSON(map[string]any{
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": finishReason,
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     1,
			"completion_tokens": 1,
			"total_tokens":      2,
		},
	}))
	chunks = append(chunks, "data: [DONE]\n\n")
	logging.DebugDump(a.Logger, a.DebugEnabled, "GLM SSE finalize 输出", chunks)
	return chunks
}

// GetOrderedParts 返回按 logic_id 排序的 parts 列表
// 用于图片响应构建，确保图片按 GLM 生成的逻辑顺序返回
func (a *GLMEventAccumulator) GetOrderedParts() []map[string]any {
	result := make([]map[string]any, 0, len(a.orderedLogicIDs))
	for _, logicID := range a.orderedLogicIDs {
		if part, ok := a.partsByLogicID[logicID]; ok {
			result = append(result, part)
		}
	}
	return result
}

// extractReasoningToolCalls 从推理内容中尝试提取工具调用
// 优先使用传入的 reasoningText，为空时依次回退到 lastFullReasoning 和 cachedFullReasoning
// 用于处理模型将工具调用输出在推理内容（think）中的情况
func (a *GLMEventAccumulator) extractReasoningToolCalls(reasoningText string) []map[string]any {
	source := reasoningText
	if source == "" {
		source = a.lastFullReasoning
	}
	if source == "" {
		source = a.cachedFullReasoning
	}
	if source == "" {
		return nil
	}
	_, toolCalls := tools.ParseToolCallsFromText(strings.TrimSpace(source))
	return SanitizeToolCalls(toolCalls, a.FallbackToolURL, a.ToolsList)
}

// extractFullTextToolCalls 用累积的完整正文再做一次全量工具调用解析。
// 流式解析器按增量分片工作，上游事件乱序或分片异常时整块调用可能丢失；
// 收尾阶段在"一条调用都没解析出来"时用它兜底。
func (a *GLMEventAccumulator) extractFullTextToolCalls() []map[string]any {
	text := strings.TrimSpace(a.cachedFullText)
	if text == "" {
		return nil
	}
	_, toolCalls := tools.ParseToolCallsFromText(text)
	if len(toolCalls) == 0 {
		return nil
	}
	return SanitizeToolCalls(toolCalls, a.FallbackToolURL, a.ToolsList)
}

// shortForLog 截断文本用于日志输出，避免打印超长正文。
func shortForLog(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// isIncreasePushPayload 判断事件是否为增量推送模式（meta_data.if_increase_push=true）。
// 该模式下 part 的 text/think 内容只包含本次新增的片段而非全量快照，
// 必须合并到已累积的 part 上，否则 computeDeltas 的 prevLen 截断会破坏流式文本
// （例如把 [function_calls] 标记拆散，导致工具调用解析失败）。
func isIncreasePushPayload(payload map[string]any) bool {
	meta, ok := payload["meta_data"].(map[string]any)
	if !ok {
		return false
	}
	increase, _ := meta["if_increase_push"].(bool)
	return increase
}

// mergeIncrementalPart 将增量片段 part 合并到已累积的 existing part。
// text/think 内容追加到同类型内容的最后一项，其他内容（如 tool_calls）直接追加；
// part 的其余字段（status、meta_data 等）以片段中的最新值为准。
// existing 为 nil 时等价于直接使用 fragment。
func mergeIncrementalPart(existing, fragment map[string]any) map[string]any {
	if existing == nil {
		return fragment
	}

	merged := map[string]any{}
	for k, v := range existing {
		merged[k] = v
	}
	for k, v := range fragment {
		merged[k] = v
	}

	existingContent, _ := existing["content"].([]any)
	fragmentContent, _ := fragment["content"].([]any)
	if len(existingContent) == 0 || len(fragmentContent) == 0 {
		merged["content"] = fragmentContent
		return merged
	}

	content := make([]any, len(existingContent))
	copy(content, existingContent)
	for _, fc := range fragmentContent {
		item, ok := fc.(map[string]any)
		if !ok {
			content = append(content, fc)
			continue
		}
		itemType, _ := item["type"].(string)
		var field string
		switch itemType {
		case "text":
			field = "text"
		case "think":
			field = "think"
		default:
			content = append(content, item)
			continue
		}
		// 追加到已累积内容中同类型的最后一项
		appended := false
		for i := len(content) - 1; i >= 0; i-- {
			prev, ok := content[i].(map[string]any)
			if !ok {
				continue
			}
			if t, _ := prev["type"].(string); t == itemType {
				fragText, _ := item[field].(string)
				if prevText, ok := prev[field].(string); ok {
					prev[field] = prevText + fragText
				} else {
					prev[field] = fragText
				}
				appended = true
				break
			}
		}
		if !appended {
			content = append(content, item)
		}
	}
	merged["content"] = content
	return merged
}

// computeDeltas 计算本次事件相对于上次的文本和推理内容增量
//
// 增量计算逻辑：
//   - 新 part：输出完整内容（前面加 \n\n 分隔）
//   - 已有 part：输出新增部分（截取 prevLen 之后的内容）
//   - 按 logic_id 有序遍历，确保输出顺序一致
//
// 返回值：(文本增量, 推理增量)
func (a *GLMEventAccumulator) computeDeltas() (string, string) {
	a.renderFullOutput()
	var textDeltaParts, reasoningDeltaParts []string

	for _, logicID := range a.orderedLogicIDs {
		renderedText := a.cachedPartTexts[logicID]
		renderedReasoning := a.cachedPartReasonings[logicID]

		// 计算文本增量
		if renderedText != "" {
			prevLen := a.partTextSent[logicID]
			isNew := !slices.Contains(a.knownLogicIDsForText, logicID)
			if isNew {
				// 新 part：输出完整内容
				a.knownLogicIDsForText = append(a.knownLogicIDsForText, logicID)
				if len(textDeltaParts) > 0 || len(a.partTextSent) > 0 {
					textDeltaParts = append(textDeltaParts, "\n\n")
				}
				textDeltaParts = append(textDeltaParts, renderedText)
			} else if len(renderedText) > prevLen {
				// 已有 part：只输出新增部分
				textDeltaParts = append(textDeltaParts, renderedText[prevLen:])
			}
			a.partTextSent[logicID] = len(renderedText)
		}

		// 计算推理增量（逻辑与文本相同）
		if renderedReasoning != "" {
			prevLen := a.partReasoningSent[logicID]
			isNew := !slices.Contains(a.knownLogicIDsForReasoning, logicID)
			if isNew {
				a.knownLogicIDsForReasoning = append(a.knownLogicIDsForReasoning, logicID)
				if len(reasoningDeltaParts) > 0 || len(a.partReasoningSent) > 0 {
					reasoningDeltaParts = append(reasoningDeltaParts, "\n\n")
				}
				reasoningDeltaParts = append(reasoningDeltaParts, renderedReasoning)
			} else if len(renderedReasoning) > prevLen {
				reasoningDeltaParts = append(reasoningDeltaParts, renderedReasoning[prevLen:])
			}
			a.partReasoningSent[logicID] = len(renderedReasoning)
		}
	}

	return strings.Join(textDeltaParts, ""), strings.Join(reasoningDeltaParts, "")
}

// renderFullOutput 将所有 parts 渲染为完整的文本和推理内容
// 使用缓存机制避免重复渲染，仅在 renderCacheDirty 为 true 时重新计算
//
// GLM part 的 content 类型：
//   - "text": 普通文本 → 直接输出
//   - "think": 推理内容 → 输出到 reasoning
//   - "code": 代码块 → 包装为 ```python ... ``` 格式
//   - "execution_output": 执行输出 → 直接输出
//   - "image": 图片 → 转换为 markdown 图片格式
//
// 返回值：(完整文本, 完整推理内容)
func (a *GLMEventAccumulator) renderFullOutput() (string, string) {
	if !a.renderCacheDirty {
		return a.cachedFullText, a.cachedFullReasoning
	}

	var textParts, reasoningParts []string
	a.cachedPartTexts = map[string]string{}
	a.cachedPartReasonings = map[string]string{}

	// 按 logic_id 有序遍历所有 parts
	for _, logicID := range a.orderedLogicIDs {
		part := a.partsByLogicID[logicID]
		if part == nil {
			continue
		}
		contentItems, ok := part["content"].([]any)
		if !ok {
			continue
		}

		var partText, partReasoning []string
		for _, c := range contentItems {
			content, ok := c.(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := content["type"].(string)
			switch itemType {
			case "text":
				partText = append(partText, fmt.Sprintf("%v", content["text"]))
			case "think":
				partReasoning = append(partReasoning, fmt.Sprintf("%v", content["think"]))
			case "code":
				partText = append(partText, "```python\n"+fmt.Sprintf("%v", content["code"])+"\n```")
			case "execution_output":
				partText = append(partText, fmt.Sprintf("%v", content["content"]))
			case "image":
				images, _ := content["image"].([]any)
				for _, img := range images {
					im, ok := img.(map[string]any)
					if !ok {
						continue
					}
					if imageURL, ok := im["image_url"].(string); ok && imageURL != "" {
						partText = append(partText, "![image]("+imageURL+")")
					}
				}
			}
		}

		renderedText := strings.TrimSpace(strings.Join(filterEmpty(partText), "\n"))
		renderedReasoning := strings.TrimSpace(strings.Join(filterEmpty(partReasoning), "\n"))
		if renderedText != "" {
			textParts = append(textParts, renderedText)
			a.cachedPartTexts[logicID] = renderedText
		}
		if renderedReasoning != "" {
			reasoningParts = append(reasoningParts, renderedReasoning)
			a.cachedPartReasonings[logicID] = renderedReasoning
		}
	}

	a.cachedFullText = strings.Join(textParts, "\n\n")
	a.cachedFullReasoning = strings.Join(reasoningParts, "\n\n")
	a.renderCacheDirty = false
	return a.cachedFullText, a.cachedFullReasoning
}

// chunkJSON 将 patch 中的字段合并到标准 chunk 模板中，序列化为 SSE 格式
// 标准模板包含 id、object、created、model 字段
// 返回格式："data: {json}\n\n"
func (a *GLMEventAccumulator) chunkJSON(patch map[string]any) string {
	payload := map[string]any{
		"id":      a.ConversationID,
		"object":  "chat.completion.chunk",
		"created": a.Created,
		"model":   a.Model,
	}
	for k, v := range patch {
		payload[k] = v
	}
	jsonStr, err := sonic.MarshalString(payload)
	if err != nil {
		return "data: {}\n\n"
	}
	return "data: " + jsonStr + "\n\n"
}

// filterEmpty 过滤掉字符串切片中的空字符串
func filterEmpty(parts []string) []string {
	var result []string
	for _, p := range parts {
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}
