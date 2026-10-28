package tools

// callargs.go — [call:name] 参数解析（JSON / XML 参数对混用兼容）
//
// 模型调用工具时本应只输出一个 JSON 对象： [call:Bash]{"command":"ls"}[/call]
// 但实际观察中存在以下退化写法（尤其模型模仿客户端原生 XML 工具格式时）：
//
//	[call:Bash]{"command</arg_value><arg_value>go build</arg_value>
//	<arg_key>description</arg_key><arg_value>build</arg_value>
//
// 即参数键以 JSON 的 `{"name` 开头、被 `</arg_value>` 截断，其后继续写
// `<arg_key>/<arg_value>` 参数对；也可能整条调用只剩 XML 参数对。旧实现依赖
// ExtractFirstJSONObject，遇到不平衡的 JSON 直接放弃整条调用，客户端表现为
// "模型没有发起工具调用"。
//
// 本文件按"键 → 值"的顺序扫描参数标签（兼容 `{"key` 与 `<arg_key>key</arg_key>` 两种键写法），
// 并在 JSON 被标签截断时用 json-repair 补全已写出的参数，尽可能让调用落地。

import (
	"regexp"
	"strings"
)

// argTokenPattern 匹配参数区域的三种词法单元（互斥，每次匹配只命中一个分支）：
//  1. 键标签：<arg_key>名称</arg_key>
//  2. 值标签：<arg_value>值</arg_value>
//  3. 退化键：{"名称 紧跟 </arg_key> 或 </arg_value>（JSON 键写到一半就被 XML 标签截断）
//
// 名称与值允许跨行（(?s)），值按非贪婪匹配到最近的 </arg_value>。
var argTokenPattern = regexp.MustCompile(`(?is)<arg_key>\s*(.*?)\s*</arg_key>|<arg_value>\s*(.*?)\s*</arg_value>|\{\s*"([^\s"<>]+)"?\s*</(?:arg_key|arg_value)>`)

// ExtractXMLArgPairs 从文本中提取 XML 风格参数（键值按出现顺序配对）。
// 值保持原始字符串（数字、布尔等类型交由调用方按工具 schema 矫正）；
// 名称或值为空、名称含尖括号/换行时跳过，重复名称只保留第一次出现的值。
// 未找到任何有效参数对时返回 nil。
func ExtractXMLArgPairs(text string) map[string]any {
	args, _ := findXMLArgPairs(text, 0)
	return args
}

// findXMLArgPairs 从 text 的 searchFrom 位置开始按"键 → 值"顺序扫描参数标签。
// 键可以是 <arg_key>名称</arg_key>，也可以是退化写法 {"名称</arg_value>；
// 紧随其后的 <arg_value>值</arg_value> 即该键的值。
// 返回参数 map（无有效键值对时为 nil）与最后一个标签的绝对结束位置（无匹配时为 -1）。
// 结束位置用于调用方推进游标，因此即使标签未配对成功也会返回。
func findXMLArgPairs(text string, searchFrom int) (map[string]any, int) {
	if searchFrom < 0 || searchFrom >= len(text) {
		return nil, -1
	}
	matches := argTokenPattern.FindAllStringSubmatchIndex(text[searchFrom:], -1)
	if len(matches) == 0 {
		return nil, -1
	}
	args := make(map[string]any, len(matches)/2)
	lastEnd := -1
	pendingKey := ""
	for _, m := range matches {
		// m[0],m[1]=整体；m[2],m[3]=<arg_key> 名称；m[4],m[5]=<arg_value> 值；m[6],m[7]=退化键名称
		lastEnd = searchFrom + m[1]
		switch {
		case m[2] >= 0:
			pendingKey = normalizeArgKey(text[searchFrom+m[2] : searchFrom+m[3]])
		case m[6] >= 0:
			pendingKey = normalizeArgKey(text[searchFrom+m[6] : searchFrom+m[7]])
		default:
			// 值标签：与最近出现的键配对，配对后清空，避免错位复用
			if pendingKey == "" {
				continue
			}
			if _, dup := args[pendingKey]; !dup {
				args[pendingKey] = strings.TrimSpace(text[searchFrom+m[4] : searchFrom+m[5]])
			}
			pendingKey = ""
		}
	}
	if len(args) == 0 {
		return nil, lastEnd
	}
	return args, lastEnd
}

// normalizeArgKey 规范化参数名：去除首尾空白与包裹的引号；为空或含尖括号/换行时返回空串。
func normalizeArgKey(raw string) string {
	key := strings.Trim(strings.TrimSpace(raw), `"`)
	if key == "" || strings.ContainsAny(key, "<>\r\n") {
		return ""
	}
	return key
}

// parseCallItems 解析 [function_calls] 块 body 中的所有 [call:name] 调用项。
// startIndex 指定第一个调用的序号起点，返回解析出的工具调用列表。
func parseCallItems(body string, startIndex int) []map[string]any {
	calls, _ := parseCallItemsFrom(body, startIndex)
	return calls
}

// parseCallItemsFrom 与 parseCallItems 相同，额外返回最后一个调用项之后的偏移，
// 供"缺少 [function_calls] 外壳"的退化格式确定需要从正文中移除的范围。
func parseCallItemsFrom(body string, startIndex int) ([]map[string]any, int) {
	var calls []map[string]any
	cursor := 0
	consumed := 0
	for cursor < len(body) {
		callStart := CallItemStartPattern.FindAllStringSubmatchIndex(body[cursor:], 1)
		if callStart == nil {
			break
		}
		// callStart[0][2]=name起始, callStart[0][3]=name结束
		nameStart := cursor + callStart[0][2]
		nameEnd := cursor + callStart[0][3]
		name := strings.TrimSpace(body[nameStart:nameEnd])
		argsStartPos := cursor + callStart[0][1]
		rest := body[argsStartPos:]

		argsMap, argsEnd := parseCallItemArgs(rest)
		if argsMap == nil || name == "" {
			// 没有可用参数或工具名为空：跳过该调用项，避免死循环
			if argsEnd > 0 {
				cursor = argsStartPos + argsEnd
			} else if closeTag := indexFold(rest, "[/call]"); closeTag != -1 {
				cursor = argsStartPos + closeTag + len("[/call]")
			} else {
				break
			}
			continue
		}

		calls = append(calls, BuildToolCall(name, argsMap, startIndex+len(calls)))

		endPos := argsStartPos + argsEnd
		if closeTagIdx := indexFold(body[endPos:], "[/call]"); closeTagIdx != -1 {
			cursor = endPos + closeTagIdx + len("[/call]")
		} else {
			cursor = endPos
		}
		consumed = cursor
	}
	return calls, consumed
}

// parseCallItemArgs 解析 [call:name] 之后的参数文本，返回参数 map 与参数结束位置（相对 rest）。
//
// 解析策略（针对模型把 JSON 与 XML 参数混写的退化输出）：
//  1. 先按完整 JSON 对象解析——JSON 字符串内即使出现 XML 标签样文本也不受影响；
//  2. 没有完整 JSON 时，一旦出现 XML 参数标签就整段截断，只保留其前面的 JSON 片段，
//     再用 json-repair 补全（模型混写时 XML 部分常把值写坏，取之反而出错）；
//  3. 截断后的 JSON 仍没给出任何有效参数（如纯 XML 写法）时，才回退到 XML 键值对；
//  4. description 等必填参数缺失由调用方（translator）按工具 schema 补默认值。
func parseCallItemArgs(rest string) (map[string]any, int) {
	// 一个调用项的参数不会越过 [/call]、块结束或下一个 [call:] 标记
	region := rest[:callItemLimit(rest)]
	if strings.TrimSpace(region) == "" {
		return nil, -1
	}

	// 1) 完整 JSON 对象
	objText, span := ExtractFirstJSONObject(region, 0)
	if objText != "" {
		args := map[string]any{}
		if parsed := TryParseJSON(objText); parsed != nil {
			args = wrapArgsMap(parsed)
		}
		if !argsAllEmpty(args) {
			return args, span[1]
		}
	}

	// 2) 截断到首个 XML 参数标签，修复剩下的 JSON 片段
	jsonPart := region[:xmlTagCut(region)]
	if args, consumed := parseJSONArgs(jsonPart); !argsAllEmpty(args) {
		if end := lastXMLTagEnd(region); end > consumed {
			consumed = end // 游标越过 XML 参数区，避免同一段参数被反复解析
		}
		return args, consumed
	}

	// 3) JSON 没给出有效参数：回退 XML 键值对（纯 XML 写法）
	if xmlArgs, lastEnd := findXMLArgPairs(region, 0); len(xmlArgs) > 0 {
		return xmlArgs, lastEnd
	}

	// 4) 都没有：沿用“JSON 解析失败仍按空参数发起调用”的旧行为
	if objText != "" {
		return map[string]any{}, span[1]
	}
	return nil, -1
}

// singleStringArgPrefixRE 匹配 {"key":" 开头的单参数 JSON 片段（值以字符串字面量开始）。
var singleStringArgPrefixRE = regexp.MustCompile(`^\{\s*"([A-Za-z0-9_.:-]+)"\s*:\s*"`)

// parseJSONArgs 解析 [call:name] 后面的 JSON 参数片段：
// 优先解析完整对象；对象不完整（被标签/流中断截断）时：
//  1. 单参数且值字符串未闭合 → 直接按原文取值（模型常把命令里的引号/正则反斜杠写错，
//     json-repair 会把 \| 吞成 |、并在多余引号处截断内容）；
//  2. 其余情况用 json-repair 补全。
//
// 返回参数 map（片段中没有 JSON 对象时为 nil）与片段内的结束位置。
func parseJSONArgs(jsonPart string) (map[string]any, int) {
	if strings.TrimSpace(jsonPart) == "" {
		return nil, -1
	}
	if objText, span := ExtractFirstJSONObject(jsonPart, 0); objText != "" {
		if parsed := TryParseJSON(objText); parsed != nil {
			return wrapArgsMap(parsed), span[1]
		}
		return map[string]any{}, span[1]
	}
	if args, end, ok := salvageUnterminatedStringArg(jsonPart); ok {
		return args, end
	}
	prefix := jsonObjectPrefix(jsonPart)
	if prefix == "" {
		return nil, -1
	}
	if repaired := RepairTruncatedJSON(prefix); repaired != prefix {
		if parsed := TryParseJSON(repaired); parsed != nil {
			return wrapArgsMap(parsed), len(jsonPart)
		}
	}
	return nil, -1
}

// salvageUnterminatedStringArg 处理 {"key":"... 形式的单参数片段：
// 直接把第一个 ":" 之后的原文当作字符串值，只还原 JSON 合法转义
// （\" \\ \n \t \r），非法转义（\| \s \d 等正则写法）原样保留。
//
// 值中出现 `","`（JSON 的键值分隔）说明片段其实是多参数结构，此时放弃原文取值，
// 交给 json-repair 处理。
func salvageUnterminatedStringArg(jsonPart string) (map[string]any, int, bool) {
	m := singleStringArgPrefixRE.FindStringSubmatchIndex(jsonPart)
	if m == nil {
		return nil, -1, false
	}
	key := jsonPart[m[2]:m[3]]
	raw := strings.TrimSpace(jsonPart[m[1]:])
	if strings.Contains(raw, `","`) {
		return nil, -1, false
	}
	// 片段以未转义的 " 结尾时，那是 JSON 字符串的闭合引号，不属于参数值
	if strings.HasSuffix(raw, `"`) && !strings.HasSuffix(raw, `\"`) {
		raw = strings.TrimSpace(strings.TrimSuffix(raw, `"`))
	}
	return map[string]any{key: unescapeJSONStringBestEffort(raw)}, len(jsonPart), true
}

// unescapeJSONStringBestEffort 尽力还原 JSON 字符串转义：
// 仅处理合法转义（\" \\ \/ \b \f \n \r \t），其他 \X 原样保留，避免吞掉正则/路径里的反斜杠。
func unescapeJSONStringBestEffort(s string) string {
	if !strings.Contains(s, `\`) {
		return strings.TrimSpace(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '"':
			b.WriteByte('"')
			i++
		case '\\':
			b.WriteByte('\\')
			i++
		case '/':
			b.WriteByte('/')
			i++
		case 'b':
			b.WriteByte('\b')
			i++
		case 'f':
			b.WriteByte('\f')
			i++
		case 'n':
			b.WriteByte('\n')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case 't':
			b.WriteByte('\t')
			i++
		default:
			// 非法转义：反斜杠原样保留（如 grep 的 \|、正则的 \s）
			b.WriteByte('\\')
		}
	}
	return strings.TrimSpace(b.String())
}

// argsAllEmpty 判断参数是否全部为空（nil、空串或纯空白），用于决定是否继续回退。
func argsAllEmpty(args map[string]any) bool {
	for _, v := range args {
		switch x := v.(type) {
		case nil:
		case string:
			if strings.TrimSpace(x) != "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// callItemLimit 返回一个调用项参数区域的结束位置：遇到 [/call]、[/function_calls]
// 或下一个 [call: 标记即截止（大小写不敏感）。
func callItemLimit(rest string) int {
	limit := len(rest)
	cut := func(idx int) {
		if idx >= 0 && idx < limit {
			limit = idx
		}
	}
	lowered := strings.ToLower(rest)
	cut(strings.Index(lowered, "[/call]"))
	cut(strings.Index(lowered, "[/function_calls]"))
	if loc := CallItemStartPattern.FindStringIndex(rest); loc != nil {
		cut(loc[0])
	}
	return limit
}

// xmlArgTagMarkers XML 参数标签的开头（大小写不敏感匹配）。
var xmlArgTagMarkers = []string{"<arg_key", "</arg_key", "<arg_value", "</arg_value"}

// xmlTagCut 返回首个 XML 参数标签在 region 中的位置；不存在时返回 region 长度。
func xmlTagCut(region string) int {
	lowered := strings.ToLower(region)
	cut := len(region)
	for _, marker := range xmlArgTagMarkers {
		if idx := strings.Index(lowered, marker); idx >= 0 && idx < cut {
			cut = idx
		}
	}
	return cut
}

// lastXMLTagEnd 返回最后一个 XML 参数标签的结束位置；不存在时返回 -1。
func lastXMLTagEnd(region string) int {
	lowered := strings.ToLower(region)
	end := -1
	for _, marker := range xmlArgTagMarkers {
		closer := marker + ">"
		if idx := strings.LastIndex(lowered, closer); idx >= 0 {
			if pos := idx + len(closer); pos > end {
				end = pos
			}
		}
	}
	return end
}

// jsonObjectPrefix 返回 s 中从第一个 '{' 到结尾的部分（用于修复被截断的 JSON 对象）；
// 不含 '{' 时返回空字符串。
func jsonObjectPrefix(s string) string {
	idx := strings.Index(s, "{")
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(s[idx:])
}

// wrapArgsMap 把解析出的 JSON 值规范为参数 map：对象原样使用，其他类型包装为 {"value": ...}。
func wrapArgsMap(parsed any) map[string]any {
	if m, ok := parsed.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": parsed}
}

// indexFold 是大小写不敏感的 strings.Index。
func indexFold(s, substr string) int {
	return strings.Index(strings.ToLower(s), strings.ToLower(substr))
}
