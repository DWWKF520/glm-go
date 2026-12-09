package tools

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/bytedance/sonic"
)

// ServerSideToolNames 存储服务端工具名称的集合（目前为空集合）。
// 用于区分客户端工具和服务端自动执行的工具，在构建提示词时会产生不同的调用指令。
var ServerSideToolNames = map[string]bool{}

// SafeJSONDumpsCompact 将任意值序列化为紧凑的 JSON 字符串（无缩进、不转义 HTML）。
// 序列化失败时返回空对象 "{}"。
func SafeJSONDumpsCompact(v any) string {
	data, err := sonic.MarshalString(v)
	if err != nil {
		return "{}"
	}
	return data
}

// safeParamNameRE 匹配参数名中不允许的字符（非字母数字、下划线、点、冒号、连字符），
// 用于 safeParameterName 将其替换为下划线
var safeParamNameRE = regexp.MustCompile(`[^a-zA-Z0-9_.:-]`)

// safeParameterName 将参数名规范化为安全的标识符格式。
// 移除所有非字母数字、下划线、点、冒号、连字符的字符（替换为下划线）。
// 如果结果为空，返回默认值 "value"。
// 用于确保从 LLM 输出中提取的参数名不包含非法字符。
func safeParameterName(value any) string {
	s := strings.TrimSpace(fmt.Sprintf("%v", value))
	s = safeParamNameRE.ReplaceAllString(s, "_")
	if s == "" {
		return "value"
	}
	return s
}

// NormalizeArguments 将工具参数规范化为 map[string]any 格式。
// 处理多种输入类型：
// - string 类型：尝试 JSON 解析，失败则包装为 {"raw": 原文本}
// - nil：返回空 map
// - map 类型：对所有 key 调用 safeParameterName 规范化
// - 其他类型：包装为 {"value": 原值}
// 确保返回值始终为 map[string]any，方便后续序列化。
func NormalizeArguments(payload any) map[string]any {
	parsed := payload
	if s, ok := parsed.(string); ok {
		if strings.TrimSpace(s) == "" {
			return map[string]any{}
		}
		var v any
		if err := sonic.UnmarshalString(s, &v); err != nil {
			return map[string]any{"raw": s}
		}
		parsed = v
	}
	if parsed == nil {
		return map[string]any{}
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return map[string]any{"value": parsed}
	}
	result := make(map[string]any, len(m))
	for k, v := range m {
		result[safeParameterName(k)] = v
	}
	return result
}

// ArgumentsIsEmpty 判断 tool_calls.arguments 字段的值是否视为空。
// 支持三种类型：nil、string（空或 "{}"）、map（长度为 0）。
// 其他类型视为非空。
func ArgumentsIsEmpty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		trimmed := strings.TrimSpace(x)
		return trimmed == "" || trimmed == "{}"
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// ExtractEmbeddedArgsFromName 兼容 GLM 服务端将参数嵌入 name 字段的异常格式。
//
// 正常情况下 GLM 返回的 tool_calls.name 应为纯工具名（如 "Read"），
// 但实际观察中会出现将参数 JSON 直接拼接在 name 后的情况，例如：
//
//	name = `Read{"file_path":"C:\\path\\file.txt"}`
//	name = `open_url{"url":"https://example.com"}}`  （含多余尾部字符）
//	name = `TodoWritetodos[{"id":"1",...}]`  （参数名+数组格式）
//
// 同时 arguments 字段为空或 {}。
//
// 本函数从 name 中分离出真正的工具名和嵌入的参数：
//  1. 优先查找 name 中第一个 '{'，用括号平衡算法提取 JSON 对象
//  2. 若无 '{' 或提取失败，查找第一个 '['，提取 JSON 数组
//     此时 '[' 之前的部分为 "工具名+参数名"，通过 knownToolNames 最长前缀匹配分离
//  3. 用 TryParseJSONLenient 宽松解析
//  4. 数组格式返回 map[string]any{paramName: arr}，对象格式直接返回 map
//
// 返回值：
//   - actualName: 真正的工具名（已 trim）
//   - args: 解析出的参数 map（ok=true 时不为 nil）
//   - ok: 是否成功从 name 中提取出嵌入参数
//
// 如果 name 中没有 '{' 或 '['、JSON 在首位（无工具名前缀）、或解析失败，
// 返回 (原 name, nil, false)。
//
// knownToolNames 用于数组格式的工具名分离（如 "TodoWritetodos" → "TodoWrite" + "todos"），
// 为空时退化为启发式：尝试找尾部的小驼峰参数名边界。
func ExtractEmbeddedArgsFromName(name string, knownToolNames ...string) (actualName string, args map[string]any, ok bool) {
	// 优先尝试对象格式：name{...}
	// 但需排除 '[' 出现在 '{' 之前的情况（数组格式 name+param[...]）
	// 否则会把 "TodoWritetodos[" 当作工具名
	braceIdx := strings.Index(name, "{")
	bracketIdx := strings.Index(name, "[")
	if braceIdx > 0 && (bracketIdx < 0 || braceIdx < bracketIdx) {
		candidate := strings.TrimSpace(name[:braceIdx])
		// 兼容 GLM 把内联 [call:xxx]{...} 标记整体塞进 name 的情形：
		// candidate 可能是 "call:todo_write]"，残留标记的 ']' 和 "call:" 前缀。
		// 清理后仍是合法工具名才采用，避免误伤其他非法前缀。
		if !isValidToolName(candidate) {
			trimmed := strings.TrimPrefix(strings.TrimSuffix(candidate, "]"), "call:")
			if isValidToolName(trimmed) {
				candidate = trimmed
			}
		}
		// candidate 必须是合法工具名（仅字母数字下划线），否则可能是数组格式的前缀
		if candidate != "" && isValidToolName(candidate) {
			jsonPart := name[braceIdx:]
			if argsStr, _ := ExtractCallArgsBalanced(jsonPart); argsStr != "" {
				if parsed := TryParseJSONLenient(argsStr); parsed != nil {
					if argsMap, isMap := parsed.(map[string]any); isMap {
						// json-repair 库对无值垃圾（如 "{invalid json}"）会捏造
						// {"invalid json": ""} 结构；全空值视为无效，不提取
						if !mapAllValuesEmpty(argsMap) {
							return candidate, argsMap, true
						}
					} else {
						// 非对象（数组、字符串等），包装为 map
						return candidate, map[string]any{"value": parsed}, true
					}
				}
			}
			// 对象格式提取失败，返回 candidate 作为工具名（去掉无效的 JSON 部分）
			return candidate, nil, false
		}
	}
	// 数组格式：name+paramName[...]
	if bracketIdx <= 0 {
		return name, nil, false
	}
	prefix := strings.TrimSpace(name[:bracketIdx])
	if prefix == "" {
		return name, nil, false
	}
	// 分离工具名和参数名
	toolName, paramName := splitToolAndParamName(prefix, knownToolNames)
	if toolName == "" {
		return name, nil, false
	}
	jsonPart := name[bracketIdx:]
	arrStr, _ := ExtractFirstJSONArray(jsonPart, 0)
	if arrStr == "" {
		return toolName, nil, false
	}
	parsed := TryParseJSONLenient(arrStr)
	if parsed == nil {
		return toolName, nil, false
	}
	arr, isArr := parsed.([]any)
	if !isArr {
		// 非数组（如对象、字符串），包装为 map
		return toolName, map[string]any{paramName: parsed}, true
	}
	return toolName, map[string]any{paramName: arr}, true
}

// mapAllValuesEmpty 判断 map 中所有值是否均为空字符串。
// json-repair 库对无可恢复内容（如 "{invalid json}"）会捏造 {"invalid json": ""} 结构，
// 此特征用于识别捏造参数，避免从垃圾 name 中误提取嵌入参数。
func mapAllValuesEmpty(m map[string]any) bool {
	for _, v := range m {
		if s, ok := v.(string); !ok || s != "" {
			return false
		}
	}
	return true
}

// isValidToolName 判断字符串是否为合法的工具名（含字母、数字、下划线、点、冒号、连字符）。
// 用于在对象格式提取时排除 "TodoWritetodos[" 这种包含非法字符（如 '['）的前缀。
func isValidToolName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == ':' || r == '-') {
			return false
		}
	}
	return true
}

// NormalizeCallPrefix 清理工具名中残留的 [call:] 标记片段。
//
// 模型偶尔会把调用标记的前缀一起写进工具名，例如 GLM 服务端原生 tool_calls
// 返回 name = "call:Grep"、"[call:Grep"、"call:Grep]" 等，
// 导致下发给客户端的工具名匹配不到任何工具而执行失败。
// 此处剥离开头重复的 "[call:" / "call:" 前缀和尾部残留的 "]"，还原真正的工具名。
// 名称中不含 "call:" 标记时原样返回（仅做首尾空白裁剪）。
func NormalizeCallPrefix(name string) string {
	s := strings.TrimSpace(name)
	if s == "" || !strings.Contains(s, "call:") {
		return s
	}
	cleaned := s
	// 循环剥离开头可能出现多次的标记前缀
	for {
		if strings.HasPrefix(cleaned, "[call:") {
			cleaned = cleaned[len("[call:"):]
			continue
		}
		if strings.HasPrefix(cleaned, "call:") {
			cleaned = cleaned[len("call:"):]
			continue
		}
		break
	}
	// 剥离尾部残留的闭括号（如 "Grep]"）
	cleaned = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(cleaned), "]"))
	// 清理结果为空说明原名只有标记本身，保留原名避免产出空工具名
	if cleaned == "" {
		return s
	}
	return cleaned
}

// winAbsLikeRE 匹配以 Windows 盘符开头的路径（C:\ 或 C:/）
var winAbsLikeRE = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// pathValueDenylist 内容型参数名：即便值以盘符开头也可能只是正文片段，
// 不能当作文件路径处理，避免破坏 content 等字符串中的反斜杠
var pathValueDenylist = map[string]bool{
	"content": true, "text": true, "old_str": true, "new_str": true,
	"new_string": true, "code": true, "query": true, "prompt": true,
	"description": true, "message": true, "command": true, "pattern": true,
	"instructions": true, "input": true, "output": true, "raw": true,
}

// NormalizePathBackslashes 归一化工具参数中文件路径的反斜杠个数。
//
// 模型输出的 Windows 路径常出现反斜杠个数错误（JSON 文本层面）：
//   - 1 个：`{"path":"c:\wkf\a"}`（\w 是非法 JSON 转义，解析阶段由
//     RepairInvalidJSONEscapes 补成 2 个）
//   - 4 个：`{"path":"c:\\\\wkf\\\\a"}`（合法转义，解析后得到 2 个真实反斜杠，
//     Windows 虽容忍但非规范写法）
//
// 本函数在参数解析完成后执行：对识别为文件路径的字符串值，把连续反斜杠折叠为
// 1 个真实反斜杠（对应 JSON 文本层的 2 个，即正确转义），UNC 前缀（\\server）
// 保留 2 个。仅处理识别为路径的值，不触碰 content、正则等含反斜杠的普通字符串。
//
// 路径识别规则（满足其一）：
//  1. 参数名含 path/dir/file/uri/cwd 等路径语义
//  2. 值以「盘符+分隔符」（C:\ 或 C:/）或 UNC 双反斜杠开头、不含换行、
//     且参数名不在内容型参数之列
//
// 递归处理数组（如 target_directories）与嵌套对象，原地修改并返回 args。
func NormalizePathBackslashes(args map[string]any) map[string]any {
	if len(args) == 0 {
		return args
	}
	for k, v := range args {
		args[k] = normalizePathValue(fmt.Sprintf("%v", k), v)
	}
	return args
}

// normalizePathValue 递归归一化单个参数值，key 为该值对应的参数名。
// 数组沿用外层参数名（如 target_directories 的元素），
// 嵌套对象则按子键重新判定。
func normalizePathValue(key string, v any) any {
	switch x := v.(type) {
	case string:
		if isPathParamValue(key, x) {
			return collapsePathBackslashes(x)
		}
	case []any:
		for i, e := range x {
			x[i] = normalizePathValue(key, e)
		}
	case map[string]any:
		for mk, mv := range x {
			x[mk] = normalizePathValue(fmt.Sprintf("%v", mk), mv)
		}
	}
	return v
}

// isPathParamValue 判断字符串值是否应按文件路径处理反斜杠归一化。
// 多行文本和超长字符串（>512）一律视为非路径。
func isPathParamValue(key string, s string) bool {
	if s == "" || len(s) > 512 || strings.ContainsAny(s, "\r\n") {
		return false
	}
	k := strings.ToLower(strings.TrimSpace(key))
	// 参数名带路径语义：path/file_path/filepath/target_paths/dir/directory/uri/cwd 等
	if strings.Contains(k, "path") || strings.Contains(k, "dir") || strings.Contains(k, "file") ||
		k == "uri" || k == "cwd" || strings.HasSuffix(k, "dir") {
		return true
	}
	// 内容型参数不做值形态判定，防止误伤正文里的路径片段
	if pathValueDenylist[k] {
		return false
	}
	// 值本身是盘符绝对路径或 UNC 路径
	return winAbsLikeRE.MatchString(s) || strings.HasPrefix(s, `\\`)
}

// collapsePathBackslashes 把路径中的连续反斜杠折叠为规范形式：
// 开头的 UNC 前缀（≥2 个）保留 2 个，其余位置的连续反斜杠一律折叠为 1 个。
// 无连续反斜杠时原样返回。
func collapsePathBackslashes(s string) string {
	if !strings.Contains(s, `\\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) && s[i] == '\\' {
		i++
	}
	// 开头段：UNC 形式保留 2 个，单个反斜杠原样保留
	switch {
	case i >= 2:
		b.WriteString(`\\`)
	case i == 1:
		b.WriteByte('\\')
	}
	// 其余部分：连续反斜杠折叠为 1 个
	for i < len(s) {
		if s[i] == '\\' {
			for i < len(s) && s[i] == '\\' {
				i++
			}
			b.WriteByte('\\')
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// splitToolAndParamName 从 "ToolNameparamName" 形式的字符串中分离工具名和参数名。
// 优先用 knownToolNames 做最长前缀匹配；无匹配时使用启发式：
// 查找首个从大写转小写的位置（驼峰边界），如 "TodoWritetodos" → "TodoWrite" + "todos"。
// 返回 (toolName, paramName)；无法分离返回 ("", "")。
func splitToolAndParamName(prefix string, knownToolNames []string) (string, string) {
	// 优先用已知工具名列表做最长前缀匹配
	if len(knownToolNames) > 0 {
		best := ""
		for _, tn := range knownToolNames {
			tn = strings.TrimSpace(tn)
			if tn == "" {
				continue
			}
			if strings.HasPrefix(prefix, tn) && len(tn) > len(best) {
				best = tn
			}
		}
		if best != "" {
			// 去掉前缀后的部分，并去除可能存在的分隔符前缀（如 _ 或 .）
			rest := strings.TrimLeft(prefix[len(best):], "_.")
			if rest != "" {
				return best, rest
			}
		}
	}
	// 启发式：找最后一个 "小写后跟大写" 的位置作为驼峰边界
	// 如 "TodoWritetodos" → 'e'→'t' 处分割 → "TodoWrite" + "todos"
	runes := []rune(prefix)
	lastBoundary := -1
	for i := 1; i < len(runes); i++ {
		if isLower(runes[i-1]) && isUpper(runes[i]) {
			lastBoundary = i
		}
	}
	if lastBoundary > 0 {
		toolName := strings.TrimSpace(prefix[:lastBoundary])
		paramName := strings.TrimSpace(prefix[lastBoundary:])
		// 参数名应以小写开头（参数名通常是小驼峰或全小写）
		if paramName != "" && toolName != "" && isLower([]rune(paramName)[0]) {
			return toolName, paramName
		}
	}
	// 启发式：查找分隔符 _ 或 . 作为边界
	// 如 "TodoWrite_todos" → "TodoWrite" + "todos"
	for _, sep := range []string{"_", "."} {
		if idx := strings.LastIndex(prefix, sep); idx > 0 {
			toolName := strings.TrimSpace(prefix[:idx])
			paramName := strings.TrimSpace(prefix[idx+1:])
			if toolName != "" && paramName != "" && isLower([]rune(paramName)[0]) {
				return toolName, paramName
			}
		}
	}
	return "", ""
}

func isUpper(r rune) bool {
	return r >= 'A' && r <= 'Z'
}

func isLower(r rune) bool {
	return r >= 'a' && r <= 'z'
}

// SerializeToolCallBlock 将工具调用序列化为 [function_calls] 格式的文本块。
// 参数 name 是工具名称，arguments 是原始参数（会被 NormalizeArguments 规范化后序列化）。
// 返回格式：[function_calls]\n[call:name]{"param":"value"}[/call]\n[/function_calls]
// 用于在提示词中向模型展示工具调用的标准格式。
func SerializeToolCallBlock(name string, arguments any) string {
	normalized := NormalizeArguments(arguments)
	argsJSON := SafeJSONDumpsCompact(normalized)
	return "[function_calls]\n[call:" + name + "]" + argsJSON + "[/call]\n[/function_calls]"
}

// SerializeToolResultBlock 将工具执行结果序列化为 ```tool_result 格式的文本块。
// 参数 toolCallID 是对应的工具调用 ID，toolName 是工具名称，content 是执行结果文本。
// 返回格式：```tool_result\n{"tool_result":{"call_id":"...","name":"...","content":"..."}}\n```
// 用于在发送给 GLM API 的消息中包含工具执行结果。
func SerializeToolResultBlock(toolCallID any, toolName, content string) string {
	payload := map[string]any{
		"tool_result": map[string]any{
			"call_id": fmt.Sprintf("%v", toolCallID),
			"name":    toolName,
			"content": content,
		},
	}
	return "```tool_result\n" + SafeJSONDumpsCompact(payload) + "\n```"
}

// 示例参数生成的最大递归深度与单个层级最多采样的可选参数个数，
// 防止深层嵌套 schema（如 AskUserQuestion）生成过长的示例。
const (
	maxSampleDepth = 4
	maxSampleProps = 12
)

// SampleArgumentsFromSchema 从 JSON Schema 格式的 parameters 中自动生成一组示例参数。
// toolName 用于参数名启发式的上下文判断（如 pattern 对 Glob 是通配符、对 Grep 是正则）。
// required 参数按声明顺序全部包含，其余可选参数按字母序采样（上限 maxSampleProps），
// 保证同一 schema 生成结果稳定。无 properties 时返回空 map。
func SampleArgumentsFromSchema(toolName string, parameters any, ep ExamplePaths) map[string]any {
	m, ok := parameters.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	props, _ := m["properties"].(map[string]any)
	if len(props) == 0 {
		return map[string]any{}
	}
	return sampleArgsFromProperties(toolName, props, requiredList(m), 0, ep)
}

// sampleArgsFromProperties 按 "required 优先（声明序）+ 其余字母序" 的确定性顺序
// 从 properties 中采样示例参数，depth 为当前嵌套深度。
func sampleArgsFromProperties(toolName string, props map[string]any, required []string, depth int, ep ExamplePaths) map[string]any {
	result := make(map[string]any)
	for _, name := range required {
		if schema, ok := props[name]; ok {
			result[name] = sampleValue(toolName, name, schema, depth, ep)
		}
	}
	var rest []string
	for name := range props {
		if _, dup := result[name]; !dup {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	if len(rest) > maxSampleProps {
		rest = rest[:maxSampleProps]
	}
	for _, name := range rest {
		result[name] = sampleValue(toolName, name, props[name], depth, ep)
	}
	return result
}

// sampleValue 根据单个参数的名称与 schema 生成一个贴近真实用法的示例值。
// 优先级：default > enum 首个值 > 按 type 与参数名启发式生成。
func sampleValue(toolName, paramName string, schema any, depth int, ep ExamplePaths) any {
	m, ok := schema.(map[string]any)
	if !ok {
		return "value"
	}
	if d, ok := m["default"]; ok && d != nil {
		return d
	}
	if e, ok := m["enum"].([]any); ok && len(e) > 0 {
		return e[0]
	}
	t, _ := m["type"].(string)
	switch t {
	case "string":
		return sampleStringValue(toolName, paramName, ep)
	case "integer", "number":
		return sampleNumberValue(paramName)
	case "boolean":
		return sampleBoolValue(paramName)
	case "array":
		if items, ok := m["items"]; ok && depth < maxSampleDepth {
			return []any{sampleValue(toolName, paramName, items, depth+1, ep)}
		}
		return []any{}
	case "object":
		if props, ok := m["properties"].(map[string]any); ok && len(props) > 0 && depth < maxSampleDepth {
			return sampleArgsFromProperties(toolName, props, requiredList(m), depth+1, ep)
		}
		return map[string]any{}
	}
	return "value"
}

// ExamplePaths 供工具调用示例使用的真实路径（从对话上下文推断得到）。
// 为空时示例沿用通用占位值（e:\project\...）；非空时改用用户真实工作目录下的路径，
// 避免模型照抄虚构示例路径导致工具调用失败。
type ExamplePaths struct {
	Dir  string // 工作目录，用于目录类参数（dir/folder/path+dir 等）
	File string // 真实文件路径，用于文件类参数
}

// dir 返回目录类示例路径；无真实值时退回通用占位值。
func (p ExamplePaths) dir() string {
	if p.Dir != "" {
		return p.Dir
	}
	return `e:\project\src`
}

// file 返回文件类示例路径；无真实文件时用工作目录下的通用占位文件名。
func (p ExamplePaths) file() string {
	if p.File != "" {
		return p.File
	}
	if p.Dir != "" {
		return p.Dir + pathSepOf(p.Dir) + "example.txt"
	}
	return `e:\project\src\app.tsx`
}

// root 返回工作目录类示例路径；无真实值时退回通用占位值。
func (p ExamplePaths) root() string {
	if p.Dir != "" {
		return p.Dir
	}
	return `e:\project`
}

// uri 返回 file:// 形式的示例路径（基于 file()）。
func (p ExamplePaths) uri() string {
	return "file:///" + strings.ReplaceAll(p.file(), `\`, "/")
}

// pathSepOf 依据路径风格返回分隔符（Windows 用 \，POSIX 用 /）。
func pathSepOf(p string) string {
	if strings.ContainsRune(p, '\\') {
		return `\`
	}
	return "/"
}

// sampleStringValue 按参数名（结合工具名上下文）启发式生成字符串示例值，
// 均为常见约定值，便于模型模仿；路径类参数优先使用真实工作目录（见 ExamplePaths）。
func sampleStringValue(toolName, name string, ep ExamplePaths) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "command_id"), strings.Contains(n, "cmd_id"):
		return "cmd_123456"
	case strings.Contains(n, "path") && strings.Contains(n, "dir"):
		return ep.dir()
	case strings.Contains(n, "path"), strings.Contains(n, "file"):
		return ep.file()
	case n == "cwd", strings.Contains(n, "workdir"), strings.Contains(n, "working_dir"):
		return ep.root()
	case strings.Contains(n, "dir"), strings.Contains(n, "folder"):
		return ep.dir()
	case strings.Contains(n, "url"):
		return "https://example.com/docs"
	case strings.Contains(n, "uri"):
		return ep.uri()
	case strings.Contains(n, "pattern"):
		// Glob 类工具的 pattern 是通配符，其余（如 Grep）按正则示例展示转义写法
		if strings.Contains(strings.ToLower(toolName), "glob") || strings.Contains(n, "glob") || strings.Contains(n, "wildcard") {
			return "**/*.tsx"
		}
		return "function\\s+\\w+"
	case strings.Contains(n, "regex"), strings.Contains(n, "expression"):
		return "function\\s+\\w+"
	case strings.Contains(n, "type"), strings.Contains(n, "mode"):
		return "default"
	case strings.Contains(n, "command"), strings.Contains(n, "script"), strings.Contains(n, "shell"):
		return "npm run build"
	case strings.Contains(n, "lang"), strings.Contains(n, "locale"):
		return "zh-CN"
	case n == "id" || strings.HasSuffix(n, "_id"):
		return "1"
	case strings.Contains(n, "query"), strings.Contains(n, "search"), strings.Contains(n, "request"), strings.Contains(n, "question"):
		return "search keywords"
	case strings.Contains(n, "description"), strings.Contains(n, "message"), strings.Contains(n, "prompt"), strings.Contains(n, "summary"), strings.Contains(n, "explanation"), strings.Contains(n, "content"), strings.Contains(n, "text"), strings.Contains(n, "str"), strings.Contains(n, "code"), strings.Contains(n, "value"):
		return "sample text"
	case strings.Contains(n, "name"):
		return "example"
	default:
		return "value"
	}
}

// sampleNumberValue 按参数名启发式生成数值示例值。
func sampleNumberValue(name string) any {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "offset"), strings.Contains(n, "skip"):
		return 0
	case strings.Contains(n, "limit"), strings.Contains(n, "count"), strings.Contains(n, "num"), strings.Contains(n, "size"), strings.Contains(n, "length"):
		return 50
	default:
		return 1
	}
}

// sampleBoolValue 按参数名启发式生成布尔示例值（blocking 类默认 true，其余默认 false）。
func sampleBoolValue(name string) bool {
	return strings.Contains(strings.ToLower(name), "block")
}

// requiredList 提取 schema 中的 required 参数名列表（保持声明顺序）。
func requiredList(schema map[string]any) []string {
	raw, _ := schema["required"].([]any)
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if s, ok := r.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// readToolUsageConstraint 根据客户端 read 工具的真实 schema 生成显式参数约束段落。
// 模型经常把 read 的参数写成 file、content、path、url 这类不存在的字段，
// 导致客户端直接报参数错误并反复重试；这里把 schema 里的参数逐个列出（含类型与必填性），
// 并给出基于真实工作目录的调用示例，明确“只允许使用这些参数名”。
// 工具列表中不存在 read（或无参数 schema）时返回空字符串。
func readToolUsageConstraint(tools []map[string]any, ep ExamplePaths) string {
	for _, tool := range tools {
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name, _ := fn["name"].(string)
		name = strings.TrimSpace(name)
		if !strings.EqualFold(name, "read") {
			continue
		}
		params, _ := fn["parameters"].(map[string]any)
		descs := paramDescriptions(params)
		if len(descs) == 0 {
			return ""
		}
		lines := []string{
			"# READ TOOL USAGE",
			"调用 read 工具时只允许使用下列参数，禁止使用 file、content、path、url 等其它字段名：",
		}
		for _, d := range descs {
			lines = append(lines, "- "+d)
		}
		if sampleArgs := SampleArgumentsFromSchema(name, params, ep); len(sampleArgs) > 0 {
			lines = append(lines, "示例：\n"+SerializeToolCallBlock(name, sampleArgs))
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

// paramDescriptions 按参数名字母序生成每个参数的单行说明（含类型与必填性）。
func paramDescriptions(params map[string]any) []string {
	props, _ := params["properties"].(map[string]any)
	if len(props) == 0 {
		return nil
	}
	required := map[string]bool{}
	for _, r := range requiredList(params) {
		required[r] = true
	}
	names := make([]string, 0, len(props))
	for n := range props {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, n := range names {
		schema, _ := props[n].(map[string]any)
		out = append(out, describeToolParam(n, schema, required[n]))
	}
	return out
}

// ToolParamUsage 生成指定工具的一行参数用法说明（用分号分隔各参数），
// 供服务端工具调用失败时告知模型正确参数（如 read 无法读取 URL 时）。
// 工具不存在或无参数 schema 时返回空字符串。
func ToolParamUsage(toolName string, toolsList []map[string]any) string {
	for _, tool := range toolsList {
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name, _ := fn["name"].(string)
		if !strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(toolName)) {
			continue
		}
		params, _ := fn["parameters"].(map[string]any)
		return strings.Join(paramDescriptions(params), "；")
	}
	return ""
}

// describeToolParam 生成单行参数说明：名称（类型，必填/可选）：描述
func describeToolParam(name string, schema map[string]any, required bool) string {
	typ, _ := schema["type"].(string)
	desc, _ := schema["description"].(string)
	desc = strings.TrimSpace(desc)
	flag := "可选"
	if required {
		flag = "必填"
	}
	meta := flag
	if typ != "" {
		meta = typ + "，" + flag
	}
	if desc == "" {
		return fmt.Sprintf("%s（%s）", name, meta)
	}
	return fmt.Sprintf("%s（%s）：%s", name, meta, desc)
}

// ToolsToPrompt 将 OpenAI 格式的工具列表转换为发送给 GLM API 的提示词文本。
// 遍历每个工具，提取函数名、描述和参数 schema，生成 Markdown 格式的工具定义，
// 并根据参数 schema 自动生成该工具的 [function_calls] 调用示例（Example 段），
// 与通用协议指令 tx 拼接为完整的提示词。
// serverSideToolNames 指定服务端工具集合。
// ep 提供从对话上下文推断出的真实工作目录/文件路径，用于替换示例中的虚构路径。
// 返回过滤掉空段落后的完整提示词文本。
func ToolsToPrompt(tools []map[string]any, serverSideToolNames map[string]bool, ep ExamplePaths) string {
	var toolNames []string
	var toolSchemas []string
	for _, tool := range tools {
		fn, _ := tool["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name := fmt.Sprintf("%v", fn["name"])
		if name == "" || name == "<nil>" {
			name = "unknown"
		}
		description := ""
		if d, ok := fn["description"].(string); ok {
			description = d
		}
		parameters := fn["parameters"]
		toolNames = append(toolNames, name)
		paramsJSON := "{}"
		if p, ok := parameters.(map[string]any); ok {
			paramsJSON = SafeJSONDumpsCompact(p)
		}
		schemaSection := "### " + name + "\n" + description + "\nParameters: " + paramsJSON
		// 从参数 schema 自动生成示例调用，内嵌到该工具段落中
		if sampleArgs := SampleArgumentsFromSchema(name, parameters, ep); len(sampleArgs) > 0 {
			schemaSection += "\nExample:\n" + SerializeToolCallBlock(name, sampleArgs)
		}
		toolSchemas = append(toolSchemas, schemaSection)
	}

	parts := []string{
		"# TOOL SCHEMAS",
		"你已经被禁止联网访问，无法访问外部链接。",
		readToolUsageConstraint(tools, ep),
		strings.Join(toolSchemas, "\n\n"),
	}
	var filtered []string
	for _, p := range parts {
		if p != "" {
			filtered = append(filtered, p)
		}
	}
	return strings.TrimSpace(strings.Join(filtered, "\n"))
}
