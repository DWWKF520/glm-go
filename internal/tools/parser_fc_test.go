package tools

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
)

func TestSplitStreamText_FunctionCalls(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		final         bool
		wantVisible   string
		wantCalls     int
		wantRemainder bool
	}{
		{
			name:        "完整 [function_calls] 块",
			input:       "[function_calls]\n[call:Skill]{\"name\":\"report-page\"}[/call]\n[/function_calls]",
			final:       false,
			wantVisible: "",
			wantCalls:   1,
		},
		{
			name:        "带前导文本的 [function_calls] 块",
			input:       "Here is the result:\n[function_calls]\n[call:Skill]{\"name\":\"report-page\"}[/call]\n[/function_calls]",
			final:       false,
			wantVisible: "Here is the result:\n",
			wantCalls:   1,
		},
		{
			name:          "不完整块 final=false 应保留在 remainder",
			input:         "text [function_calls]\n[call:Skill]",
			final:         false,
			wantVisible:   "text ",
			wantCalls:     0,
			wantRemainder: true,
		},
		{
			name:        "不完整块 final=true 应尝试挽救",
			input:       "text [function_calls]\n[call:Skill]{\"name\":\"x\"}[/call]",
			final:       true,
			wantVisible: "text ",
			wantCalls:   1,
		},
		{
			name:        "多个调用",
			input:       "[function_calls]\n[call:A]{\"k\":\"v1\"}[/call]\n[call:B]{\"k\":\"v2\"}[/call]\n[/function_calls]",
			final:       false,
			wantVisible: "",
			wantCalls:   2,
		},
		{
			name:        "纯文本无标记",
			input:       "Hello, how can I help?",
			final:       false,
			wantVisible: "Hello, how can I help?",
			wantCalls:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			visible, remainder, calls := SplitStreamText(tt.input, tt.final)
			if len(calls) != tt.wantCalls {
				t.Errorf("got %d calls, want %d", len(calls), tt.wantCalls)
			}
			if visible != tt.wantVisible {
				t.Errorf("visible = [%s], want [%s]", visible, tt.wantVisible)
			}
			if tt.wantRemainder && remainder == "" {
				t.Error("expected non-empty remainder but got empty")
			}
			if !tt.wantRemainder && remainder != "" {
				t.Errorf("expected empty remainder but got [%s]", remainder)
			}
		})
	}
}

func TestStreamingToolParser_FunctionCalls(t *testing.T) {
	parser := NewStreamingToolParser()

	// 模拟流式输入
	chunks := []string{
		"Let me ",
		"search for ",
		"that.\n[",
		"function_calls",
		"]\n[call:",
		"Skill]{\"name\":",
		"\"report-page\"}",
		"[/call]\n[/",
		"function_calls]",
	}

	var allVisible string
	for _, chunk := range chunks {
		visible := parser.Consume(chunk)
		allVisible += visible
	}

	if parser.IsToolCallCompleted() != true {
		t.Error("expected tool call to be completed")
	}
	if len(parser.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(parser.ToolCalls))
	}
	fn, _ := parser.ToolCalls[0]["function"].(map[string]any)
	if fn == nil || fn["name"] != "Skill" {
		t.Errorf("expected tool name Skill, got %v", fn)
	}
	// 可见文本不应包含 function_calls 标记
	if len(allVisible) > 0 && strings.Contains(allVisible, "[function_calls]") {
		t.Errorf("visible text should not contain [function_calls]: %s", allVisible)
	}
}

// TestParseToolCallsFromText_ArgKeyValue 验证模型把 JSON 参数写成一半后
// 改写成 <arg_key>/<arg_value> 参数对的混合格式仍能被解析（真实场景）。
func TestParseToolCallsFromText_ArgKeyValue(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantName  string
		wantArgs  map[string]any
		wantCalls int
	}{
		{
			name: "JSON 被截断后接 XML 参数对（无闭合标签）",
			input: "[function_calls] [call:Bash]{\"command\":\"cd /home/wkf/Shotwise/server-go && go.exe build ./... " +
				"&& echo VET_OK</arg_value><arg_key>description</arg_key><arg_value>Build server-go module with go.exe</arg_value>" +
				"<arg_key>timeout</arg_key><arg_value>300000</arg_value> 看一下这种能不能修复，就是将提取<arg_key></arg_key>",
			wantName:  "Bash",
			wantCalls: 1,
			// 出现 XML 参数标签后整段截断，只保留 JSON 前半段修出的 command；
			// description 由 translator 按 schema 补默认值（不在此层处理）
			wantArgs: map[string]any{
				"command": "cd /home/wkf/Shotwise/server-go && go.exe build ./... && echo VET_OK",
			},
		},
		{
			name:      "完整块中仅 XML 参数对",
			input:     "[function_calls]\n[call:Read]<arg_key>file_path</arg_key><arg_value>/tmp/a.txt</arg_value>[/call]\n[/function_calls]",
			wantName:  "Read",
			wantCalls: 1,
			wantArgs:  map[string]any{"file_path": "/tmp/a.txt"},
		},
		{
			name: "单参数值未闭合、内层引号未转义（正则 \\| 不被吞掉）",
			input: "[function_calls] [call:Bash]{\"command\":\"grep -rn \"product_already_exists\\|AddProduct\\|CreateProduct\" " +
				"/home/lqs/Shotwise/server-go/internal --include=\"*.go\" | grep -v _test | head -15" +
				"</arg_value><arg_key>description</arg_key><arg_value>Find product creation logic in Go</arg_value>",
			wantName:  "Bash",
			wantCalls: 1,
			wantArgs: map[string]any{
				"command": `grep -rn "product_already_exists\|AddProduct\|CreateProduct" /home/lqs/Shotwise/server-go/internal --include="*.go" | grep -v _test | head -15`,
			},
		},
		{
			name:      "完整 JSON 后追加 XML 参数对",
			input:     "[function_calls][call:Grep]{\"pattern\":\"foo\"}<arg_key>path</arg_key><arg_value>/src</arg_value>[/call][/function_calls]",
			wantName:  "Grep",
			wantCalls: 1,
			wantArgs:  map[string]any{"pattern": "foo"},
		},
		{
			name:      "JSON 字符串内的 XML 标签不被当作参数",
			input:     "[function_calls][call:Write]{\"content\":\"use <arg_key>x</arg_key><arg_value>y</arg_value>\"}[/call][/function_calls]",
			wantName:  "Write",
			wantCalls: 1,
			wantArgs:  map[string]any{"content": "use <arg_key>x</arg_key><arg_value>y</arg_value>"},
		},
		{
			name:      "空参数调用不受影响",
			input:     "[function_calls][call:Ping]{}[/call][/function_calls]",
			wantName:  "Ping",
			wantCalls: 1,
			wantArgs:  map[string]any{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleaned, calls := ParseToolCallsFromText(tt.input)
			if len(calls) != tt.wantCalls {
				t.Fatalf("got %d calls, want %d", len(calls), tt.wantCalls)
			}
			fn, _ := calls[0]["function"].(map[string]any)
			if fn == nil {
				t.Fatal("function field missing")
			}
			if fn["name"] != tt.wantName {
				t.Errorf("name = %v, want %v", fn["name"], tt.wantName)
			}
			var gotArgs map[string]any
			if err := sonic.UnmarshalString(fn["arguments"].(string), &gotArgs); err != nil {
				t.Fatalf("arguments is not valid JSON: %v", fn["arguments"])
			}
			if !reflect.DeepEqual(gotArgs, tt.wantArgs) {
				t.Errorf("args = %#v, want %#v", gotArgs, tt.wantArgs)
			}
			if strings.Contains(cleaned, "[function_calls]") || strings.Contains(cleaned, "<arg_key>") {
				t.Errorf("cleaned text should not contain tool markers: %q", cleaned)
			}
		})
	}
}

// TestSplitStreamText_ArgKeyValueSalvage 验证流式收尾时能从混合格式中挽救调用。
func TestSplitStreamText_ArgKeyValueSalvage(t *testing.T) {
	input := "text [function_calls]\n[call:Bash]{\"command\":\"go build" +
		"</arg_value><arg_key>timeout</arg_key><arg_value>30</arg_value>"
	visible, _, calls := SplitStreamText(input, true)
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	fn, _ := calls[0]["function"].(map[string]any)
	var args map[string]any
	if err := sonic.UnmarshalString(fn["arguments"].(string), &args); err != nil {
		t.Fatalf("arguments is not valid JSON: %v", fn["arguments"])
	}
	if args["command"] != "go build" {
		t.Errorf("args = %#v, want command=go build", args)
	}
	if visible != "text " {
		t.Errorf("visible = %q, want %q", visible, "text ")
	}
}

func TestParseToolCallsFromText_FunctionCalls(t *testing.T) {
	text := "Some text [function_calls]\n[call:Skill]{\"name\":\"report-page\"}[/call]\n[/function_calls] end"
	cleaned, calls := ParseToolCallsFromText(text)
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	if strings.Contains(cleaned, "[function_calls]") {
		t.Errorf("cleaned text should not contain [function_calls]: %s", cleaned)
	}
}

// TestParseToolCallsFromText_BareCallMangledKey 验证真实退化格式：
// 省略 [function_calls] 外壳，且首个参数键写成 `{"command` 后被 </arg_value> 截断，
// 其后才用 <arg_key>/<arg_value> 写剩余参数。
func TestParseToolCallsFromText_BareCallMangledKey(t *testing.T) {
	cmd := `grep -rn "AssetSidebar" /home/wkf/Shotwise/frontend/src -l --include=".tsx" --include=".ts"; echo ---; grep -rln "AssetSidebar" /home/wkf/Shotwise/frontend/src --include="*.test.tsx"`
	input := "[call:Bash]{\"command</arg_value><arg_value>" + cmd + "</arg_value>" +
		"<arg_key>description</arg_key><arg_value>Find usages and tests of AssetSidebar</arg_value>"

	cleaned, calls := ParseToolCallsFromText(input)
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	fn, _ := calls[0]["function"].(map[string]any)
	if fn == nil || fn["name"] != "Bash" {
		t.Fatalf("function = %#v, want name Bash", fn)
	}
	var args map[string]any
	if err := sonic.UnmarshalString(fn["arguments"].(string), &args); err != nil {
		t.Fatalf("arguments is not valid JSON: %v", fn["arguments"])
	}
	if args["command"] != cmd {
		t.Errorf("command = %q, want %q", args["command"], cmd)
	}
	if args["description"] != "Find usages and tests of AssetSidebar" {
		t.Errorf("description = %q", args["description"])
	}
	if strings.Contains(cleaned, "[call:") {
		t.Errorf("cleaned text should not contain call markers: %q", cleaned)
	}
}

// TestSplitStreamText_BareCallSalvage 验证流式收尾时能挽救缺少外壳的调用。
func TestSplitStreamText_BareCallSalvage(t *testing.T) {
	input := "text\n[call:Bash]{\"command\":\"go build</arg_value><arg_key>timeout</arg_key><arg_value>30</arg_value>"
	visible, _, calls := SplitStreamText(input, true)
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	fn, _ := calls[0]["function"].(map[string]any)
	var args map[string]any
	if err := sonic.UnmarshalString(fn["arguments"].(string), &args); err != nil {
		t.Fatalf("arguments is not valid JSON: %v", fn["arguments"])
	}
	if args["command"] != "go build" {
		t.Errorf("args = %#v, want command=go build", args)
	}
	if visible != "text\n" {
		t.Errorf("visible = %q, want %q", visible, "text\n")
	}
}

// TestFindBareCallStart_Guard 验证正文中顺带提及的 [call:xxx] 不会被误判为调用。
func TestFindBareCallStart_Guard(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "行首且紧跟 JSON", input: "[call:Bash]{\"command\":\"ls\"}", want: true},
		{name: "缩进行首且紧跟 XML", input: "  [call:Bash]<arg_key>command</arg_key>", want: true},
		{name: "正文中间提及", input: "运行 [call:Bash]{\"command\":\"ls\"} 即可", want: false},
		{name: "代码块内示例", input: "```\n[call:Bash]{\"command\":\"ls\"}\n```", want: false},
		{name: "行首但后面是文字", input: "[call:Bash] 的用法如下", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FindBareCallStart(tt.input, 0) != nil
			if got != tt.want {
				t.Errorf("FindBareCallStart(%q) found = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

// TestParseToolCallsFromText_EscapedQuotesTruncatedJSON 验证参数值内含转义引号、
// 且 JSON 在 </arg_value> 前被截断（缺少闭合 }）时，命令字符串仍完整保留。
func TestParseToolCallsFromText_EscapedQuotesTruncatedJSON(t *testing.T) {
	cmd := `export PATH="$HOME/.local/go/bin:$HOME/go/bin:$PATH"; cd /home/lqs/Shotwise/server-go; ` +
		`go vet ./cmd/shotwised ./internal/infra/logging ./internal/config && go test ./cmd/... -count=1 2>&1 | tail -5; echo EXIT=?`
	// 文本层里引号按 JSON 规则转义
	jsonCmd := strings.ReplaceAll(cmd, `"`, `\"`)
	input := "[function_calls] [call:Bash]{\"command\":\"" + jsonCmd + "\"</arg_value>" +
		"<arg_key>description</arg_key><arg_value>Vet and run cmd tests including smoke test</arg_value>" +
		"<arg_key>timeout</arg_key><arg_value>300000</arg_value>"

	_, calls := ParseToolCallsFromText(input)
	if len(calls) != 1 {
		t.Fatalf("got %d calls, want 1", len(calls))
	}
	fn, _ := calls[0]["function"].(map[string]any)
	var args map[string]any
	if err := sonic.UnmarshalString(fn["arguments"].(string), &args); err != nil {
		t.Fatalf("arguments is not valid JSON: %v", fn["arguments"])
	}
	if args["command"] != cmd {
		t.Errorf("command = %q, want %q", args["command"], cmd)
	}
	// 截断后 XML 段的 description/timeout 丢弃，由 translator 补默认 description
}

// TestExtractEmbeddedArgsFromName 验证 name 字段内嵌参数的分离逻辑。
func TestExtractEmbeddedArgsFromName(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantName  string
		wantArgs  map[string]any
		wantOK    bool
		knownTool string
	}{
		{
			// 真实场景：GLM 把内联 [call:todo_write]{...} 标记整体塞进 name，
			// 残留 ']' 和 "call:" 前缀；修复前会掉进 '_' 启发式，
			// 错误产出 name="call:todo"、args={"write]{"todos": [...]}
			name:     "内联标记整体塞入 name（call: 前缀 + 尾部 ]）",
			input:    `call:todo_write]{"todos":[{"content":"加载 report-page 技能","status":"completed"}]}`,
			wantName: "todo_write",
			wantArgs: map[string]any{
				"todos": []any{map[string]any{"content": "加载 report-page 技能", "status": "completed"}},
			},
			wantOK: true,
		},
		{
			name:     "仅残留尾部 ]",
			input:    `Read]{"file_path":"/tmp/a.txt"}`,
			wantName: "Read",
			wantArgs: map[string]any{"file_path": "/tmp/a.txt"},
			wantOK:   true,
		},
		{
			name:     "常规对象格式不受影响",
			input:    `Read{"file_path":"C:\\path\\file.txt"}`,
			wantName: "Read",
			wantArgs: map[string]any{"file_path": `C:\path\file.txt`},
			wantOK:   true,
		},
		{
			name:      "数组格式不受影响",
			input:     `TodoWritetodos[{"id":"1","content":"x"}]`,
			knownTool: "TodoWrite",
			wantName:  "TodoWrite",
			wantArgs:  map[string]any{"todos": []any{map[string]any{"id": "1", "content": "x"}}},
			wantOK:    true,
		},
		{
			// 清理后仍非法（如纯垃圾前缀）不应被采用，避免误伤
			name:     "清理后仍非法则不提取",
			input:    `bad name!]{"a":1}`,
			wantName: `bad name!]{"a":1}`,
			wantOK:   false,
		},
		{
			name:     "无内嵌参数原样返回",
			input:    "todo_write",
			wantName: "todo_write",
			wantOK:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			known := []string{}
			if tt.knownTool != "" {
				known = append(known, tt.knownTool)
			}
			gotName, gotArgs, ok := ExtractEmbeddedArgsFromName(tt.input, known...)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (name=%q args=%v)", ok, tt.wantOK, gotName, gotArgs)
			}
			if gotName != tt.wantName {
				t.Errorf("name = %q, want %q", gotName, tt.wantName)
			}
			if tt.wantOK && !reflect.DeepEqual(gotArgs, tt.wantArgs) {
				t.Errorf("args = %#v, want %#v", gotArgs, tt.wantArgs)
			}
		})
	}
}

// TestNormalizePathBackslashes 验证文件路径参数的反斜杠个数归一化。
// 用原始字符串表示解析后的真实值：`\\` 是两个真实反斜杠字符。
func TestNormalizePathBackslashes(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
		want map[string]any
	}{
		{
			// 真实场景：JSON 文本 {"path":"C:\\\\wkf\\\\a.txt"} 解析后得到双反斜杠路径
			name: "路径参数文本层 4 个反斜杠折叠为单个",
			args: map[string]any{"path": `C:\\wkf\\Shotwise\\a.txt`},
			want: map[string]any{"path": `C:\wkf\Shotwise\a.txt`},
		},
		{
			name: "已是规范单反斜杠的路径不变",
			args: map[string]any{"path": `C:\wkf\a.txt`},
			want: map[string]any{"path": `C:\wkf\a.txt`},
		},
		{
			name: "正则参数不受影响",
			args: map[string]any{"pattern": `func\\s+\w+`},
			want: map[string]any{"pattern": `func\\s+\w+`},
		},
		{
			name: "content 内容参数即使以盘符开头也不处理",
			args: map[string]any{"content": `C:\\a\\b`},
			want: map[string]any{"content": `C:\\a\\b`},
		},
		{
			name: "数组参数（target_directories）递归处理",
			args: map[string]any{"target_directories": []any{`D:\\proj\\src`, `/posix/path`}},
			want: map[string]any{"target_directories": []any{`D:\proj\src`, `/posix/path`}},
		},
		{
			name: "UNC 路径保留开头双反斜杠，其余折叠",
			args: map[string]any{"path": `\\\\server\\share\\a.txt`},
			want: map[string]any{"path": `\\server\share\a.txt`},
		},
		{
			name: "参数名无路径语义但值是盘符绝对路径也处理",
			args: map[string]any{"target": `E:\\out\\x.go`},
			want: map[string]any{"target": `E:\out\x.go`},
		},
		{
			name: "多行内容不当作路径",
			args: map[string]any{"file_note": "line1\\line2\nline3"},
			want: map[string]any{"file_note": "line1\\line2\nline3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NormalizePathBackslashes(tt.args)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NormalizePathBackslashes() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// TestNormalizeCallPrefix 验证工具名中 [call:] 标记残留的清理逻辑。
func TestNormalizeCallPrefix(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		// 真实场景：GLM 服务端原生 tool_calls 把 name 输出为 "call:Grep"
		{name: "纯 call: 前缀", input: "call:Grep", want: "Grep"},
		{name: "带方括号前缀", input: "[call:Grep", want: "Grep"},
		{name: "前缀加尾部残留]", input: "call:todo_write]", want: "todo_write"},
		{name: "重复前缀", input: "call:call:Read", want: "Read"},
		{name: "前后空白", input: "  call:Grep  ", want: "Grep"},
		{name: "普通工具名不受影响", input: "Grep", want: "Grep"},
		{name: "中间含 call: 不剥离", input: "my_call:tool", want: "my_call:tool"},
		{name: "只有标记本身保留原名", input: "call:]", want: "call:]"},
		{name: "空字符串", input: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeCallPrefix(tt.input); got != tt.want {
				t.Errorf("NormalizeCallPrefix(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// TestRepairTruncatedJSON 验证畸形 JSON 的自动修复（委托 json-repair 库）。
// 采用值比较：库会重建 JSON（键序可能重排），字符串比较无意义。
func TestRepairTruncatedJSON(t *testing.T) {
	// want 为 nil 表示期望无法修复、原样返回
	tests := []struct {
		name  string
		input string
		want  any
	}{
		{
			// 用户日志 glm-go_20260817_003635.log L47 的真实场景：缺少结尾 }
			name:  "缺少结尾大括号",
			input: `{"query": "灵巧手 仿生手 机器人技术 发展趋势", "num": "5", "lr": "lang_zh"`,
			want:  map[string]any{"query": "灵巧手 仿生手 机器人技术 发展趋势", "num": "5", "lr": "lang_zh"},
		},
		{
			name:  "字符串被截断",
			input: `{"query": "灵巧手 仿`,
			want:  map[string]any{"query": "灵巧手 仿"},
		},
		{
			name:  "字符串末尾悬挂反斜杠",
			input: `{"path": "e:\\test\`,
			want:  map[string]any{"path": `e:\test`},
		},
		{
			name:  "尾随逗号",
			input: `{"a": 1,`,
			want:  map[string]any{"a": float64(1)},
		},
		{
			// 库比旧手写实现更激进：悬空键补空字符串而非删除
			name:  "悬空键（冒号后无值）",
			input: `{"a": 1, "b":`,
			want:  map[string]any{"a": float64(1), "b": ""},
		},
		{
			name:  "键名后截断",
			input: `{"a": 1, "b"`,
			want:  map[string]any{"a": float64(1), "b": ""},
		},
		{
			name:  "嵌套结构截断",
			input: `{"todos": [{"id": "1"`,
			want:  map[string]any{"todos": []any{map[string]any{"id": "1"}}},
		},
		{
			name:  "数组截断",
			input: `{"a": [1, 2`,
			want:  map[string]any{"a": []any{float64(1), float64(2)}},
		},
		{
			// 库的额外能力：单引号 + 缺逗号
			name:  "单引号和缺逗号",
			input: `{'a': 'x' 'b': 'y'`,
			want:  map[string]any{"a": "x", "b": "y"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RepairTruncatedJSON(tt.input)
			if tt.want == nil {
				if got != tt.input {
					t.Errorf("RepairTruncatedJSON(%q) = %q, want 原样返回", tt.input, got)
				}
				return
			}
			var parsed any
			if err := sonic.UnmarshalString(got, &parsed); err != nil {
				t.Fatalf("repaired result is not valid JSON: %q: %v", got, err)
			}
			if !reflect.DeepEqual(parsed, tt.want) {
				t.Errorf("RepairTruncatedJSON(%q) parsed = %#v, want %#v", tt.input, parsed, tt.want)
			}
		})
	}

	// 合法 JSON 原样返回（不经过库，保持调用方 repaired != original 语义）
	t.Run("合法JSON原样返回", func(t *testing.T) {
		input := `{"a": 1, "b": [true, null]}`
		if got := RepairTruncatedJSON(input); got != input {
			t.Errorf("valid JSON should be returned as-is, got %q", got)
		}
	})

	// 空输入 / 纯文本（无可恢复内容）原样返回
	for _, input := range []string{"", "   ", "Sure, here is the result:"} {
		if got := RepairTruncatedJSON(input); got != input {
			t.Errorf("RepairTruncatedJSON(%q) = %q, want 原样返回", input, got)
		}
	}
}

// TestReadToolUsageConstraint 验证提示词中的 read 参数约束按真实 schema 生成，
// 而不是写入 file/content 这类不存在的字段。
func TestReadToolUsageConstraint(t *testing.T) {
	toolsList := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":        "Read",
			"description": "读取文件内容",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"file_path": map[string]any{"type": "string", "description": "要读取的文件路径"},
					"offset":    map[string]any{"type": "number", "description": "起始行号"},
					"limit":     map[string]any{"type": "number", "description": "最多读取行数"},
				},
				"required": []any{"file_path"},
			},
		},
	}}
	prompt := ToolsToPrompt(toolsList, nil, ExamplePaths{File: "/home/lqs/app.tsx"})

	// 参数约束段落存在，且只出现真实参数名
	if !strings.Contains(prompt, "# READ TOOL USAGE") {
		t.Fatalf("缺少 read 参数约束段落:\n%s", prompt)
	}
	if !strings.Contains(prompt, "file_path（string，必填）") {
		t.Errorf("未列出必填参数 file_path:\n%s", prompt)
	}
	if !strings.Contains(prompt, "offset（number，可选）") {
		t.Errorf("未列出可选参数 offset:\n%s", prompt)
	}
	// 示例应使用真实文件路径
	if !strings.Contains(prompt, "/home/lqs/app.tsx") {
		t.Errorf("示例未使用真实文件路径:\n%s", prompt)
	}

	// 没有 read 工具时不应生成该段落
	bashOnly := ToolsToPrompt([]map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name": "Bash",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
				"required":   []any{"command"},
			},
		},
	}}, nil, ExamplePaths{})
	if strings.Contains(bashOnly, "# READ TOOL USAGE") {
		t.Errorf("无 read 工具时不应输出 read 约束:\n%s", bashOnly)
	}
}
