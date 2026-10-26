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
// 兼容三种写法：
//  1. 标准 JSON：{"file_path":"a.go"}
//  2. 仅 XML 参数对：<arg_key>file_path</arg_key><arg_value>a.go</arg_value>
//  3. 混用：JSON 参数被 <arg_key> 截断（缺引号/括号），其后继续写 XML 参数对
//
// 既没有 JSON 也没有 XML 参数对时返回 (nil, -1)，由调用方沿用跳过逻辑。
func parseCallItemArgs(rest string) (map[string]any, int) {
	// 一个调用项的参数不会越过 [/call]、块结束或下一个 [call:] 标记
	region := rest[:callItemLimit(rest)]
	if strings.TrimSpace(region) == "" {
		return nil, -1
	}

	objText, span := ExtractFirstJSONObject(region, 0)
	if objText != "" {
		// 完整 JSON：以 JSON 参数为准，只在 JSON 之后补充 XML 参数对，
		// 避免把 JSON 字符串内的 <arg_key> 文本误判为参数
		args := map[string]any{}
		if parsed := TryParseJSON(objText); parsed != nil {
			args = wrapArgsMap(parsed)
		}
		xmlArgs, lastEnd := findXMLArgPairs(region, span[1])
		end := span[1]
		if lastEnd > end {
			end = lastEnd
		}
		for k, v := range xmlArgs {
			if _, dup := args[k]; !dup {
				args[k] = v
			}
		}
		return args, end
	}

	// 没有完整 JSON：可能是纯 XML 参数对，或 JSON 参数被 XML 标签截断（缺引号/括号）
	xmlArgs, lastEnd := findXMLArgPairs(region, 0)
	if len(xmlArgs) == 0 {
		return nil, -1
	}
	// XML 参数对的键值完整，优先采用；截断 JSON 里修复出的参数只补缺失的键
	args := make(map[string]any, len(xmlArgs)+1)
	for k, v := range xmlArgs {
		args[k] = v
	}
	if prefix := jsonObjectPrefix(region[:jsonTagCut(region)]); prefix != "" {
		if repaired := RepairTruncatedJSON(prefix); repaired != prefix {
			if parsed := TryParseJSON(repaired); parsed != nil {
				for k, v := range wrapArgsMap(parsed) {
					if _, exists := args[k]; !exists {
						args[k] = v
					}
				}
			}
		}
	}
	return args, lastEnd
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

// jsonTagCut 返回首个 XML 参数标签（<arg_key 或悬空的 </arg_value>）在 region 中的位置，
// 用于把 JSON 参数区域与 XML 参数对切分开；不存在时返回 region 长度。
func jsonTagCut(region string) int {
	lowered := strings.ToLower(region)
	cut := len(region)
	for _, marker := range []string{"<arg_key", "</arg_value>"} {
		if idx := strings.Index(lowered, marker); idx >= 0 && idx < cut {
			cut = idx
		}
	}
	return cut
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
