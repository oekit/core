package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	pkgerrors "github.com/oekit/pkg/errors"
)

// envPattern matches ${VAR} or ${VAR:default} placeholders.
var envPattern = regexp.MustCompile(`\$\{([^}:]+)(?::([^}]*))?\}`)

// expandEnv replaces ${VAR} and ${VAR:default} placeholders in data with
// environment variable values. If VAR is unset and a default is provided,
// the default value is used. Unset VAR without default preserves the placeholder
// as-is (i.e. the literal "${VAR}" string becomes the config value).
//
// 替换发生在 YAML 解码**之前**，无法感知占位符所在的标量上下文，因此对会让
// 值**静默损坏**的替换值 fail-closed 报错（不回显值本身——这类值多半是密钥）。
// 拦截面（F3 起以**拒载黑名单**表达，不做结构感知）：
//   - 空串 / `null` / `Null` / `NULL` / `~`：解码为 null——int 变 0、bool 变
//     false，且 FieldSet 仍把占位符当「显式提供」，default 被跳过；
//   - 前导 `!`（tag）/ `>`、`|`（块标量指示符）/ `&`、`*`（锚点、别名）/
//     `#`（注释）/ 空白（缩进与标量结构）：值被重释或丢弃；
//   - 换行/回车（双引号标量折叠为空格）、` #`（后半截被当注释截断）、反斜杠
//     （core#83：双引号标量里 `\n`/`\t`/`\\` 被重新解释）；
//   - 前导引号 `"` / `'`（成对闭合时 YAML 剥引号，`”` 变空串）与前导
//     `[` / `{`（流集合指示符，字符串被重释成列表/映射）（core#372）。
//
// 落在 YAML 注释里的占位符（整行注释或行尾注释）不参与解码，直接跳过替换、
// 保留原文且不触发拒载（core#373）；注释判定见 yamlCommentSpans。
//
// 局限：这是**文本级保守拦截**，引号里的合法字面量（如 `token: "null"`）也
// 会被一并拒掉——解码前拿不到上下文，误伤是 fail-closed 的代价。后续方向是
// 结构感知注入（先解析 YAML 节点树，再按标量位置决定是否可以安全替换），届时
// 本黑名单可收窄为「结构上仍不安全」的残留面。多行证书/含注释符的 token 这类
// 值现在请经 ApplyEnvOverlay（结构体级注入，无文本上下文问题）传入（core#59）。
func expandEnv(data []byte) ([]byte, error) {
	var expandErr error
	comments := yamlCommentSpans(data)
	ci := 0
	matches := envPattern.FindAllSubmatchIndex(data, -1)
	out := make([]byte, 0, len(data))
	last := 0
	for _, m := range matches {
		start, end := m[0], m[1]
		for ci < len(comments) && comments[ci].end <= start {
			ci++
		}
		if ci < len(comments) && start >= comments[ci].start && start < comments[ci].end {
			// 注释不参与解码：占位符保留原文，既不替换也不触发拒载（core#373）。
			continue
		}
		out = append(out, data[last:start]...)
		last = end
		key := string(data[m[2]:m[3]])
		if val, ok := os.LookupEnv(key); ok {
			if snippet, reason := yamlCorruptingValue(val); snippet != "" {
				if expandErr == nil {
					expandErr = pkgerrors.Newf("expand ${%s}: env value contains %s — %s; refusing to load a silently corrupted config value, inject it via ApplyEnvOverlay instead", key, snippet, reason)
				}
				out = append(out, data[start:end]...) // 报错即中止加载，占位符保留与否不影响结果
				continue
			}
			out = append(out, val...)
			continue
		}
		// groups[2] (m[4]) is -1 when ":default" part is absent → preserve placeholder
		if m[4] < 0 {
			out = append(out, data[start:end]...)
			continue
		}
		out = append(out, data[m[4]:m[5]]...)
	}
	out = append(out, data[last:]...)
	if expandErr != nil {
		return out, &envExpandErr{err: expandErr}
	}
	return out, nil
}

// yamlCommentSpan 记录一段 YAML 注释在原文中的字节区间 [start, end)（含
// 起始 '#'，不含行尾换行）。
type yamlCommentSpan struct {
	start int
	end   int
}

// yamlCommentSpans 逐行扫描 YAML 文本，返回所有注释区间。
//
// 注释判定按 YAML 词法：'#' 在行首或前面是空白、且不处于单/双引号标量内时
// 开始注释（'a#b' 里的 '#' 不是注释）。单/双引号状态**跨行保持**：引号标量
// 可跨行折叠（"line1\nline2 # x"），续行上的 '#' 仍在引号内不是注释，状态在
// 闭合引号处收口（core#409）——逐行重置会让续行的 ' #' 被误判为注释、其后
// ${VAR} 静默不展开。块标量（'|' / '>'）内容行里的 '#' 是
// 正文不是注释——按 header 行缩进跟踪块标量范围，避免把正文里的占位符误当
// 注释跳过而不展开。
func yamlCommentSpans(data []byte) []yamlCommentSpan {
	var spans []yamlCommentSpan
	blockIndent := -1                  // 当前块标量 header 行的缩进；-1 表示不在块标量内
	inSingle, inDouble := false, false // 引号标量状态跨行保持（core#409）
	pos := 0
	for pos < len(data) {
		lineStart := pos
		lineEnd := pos
		for lineEnd < len(data) && data[lineEnd] != '\n' {
			lineEnd++
		}
		pos = lineEnd
		if pos < len(data) {
			pos++ // 跳过 '\n'
		}
		content := data[lineStart:lineEnd]
		if len(content) > 0 && content[len(content)-1] == '\r' {
			content = content[:len(content)-1]
		}
		indent := 0
		for indent < len(content) && content[indent] == ' ' {
			indent++
		}
		if blockIndent >= 0 {
			if indent == len(content) || indent > blockIndent {
				continue // 块标量内容行（空行或缩进更深）：'#' 是正文
			}
			blockIndent = -1
		}
		comment := -1
		for i := 0; i < len(content); i++ {
			c := content[i]
			switch {
			case inSingle:
				if c == '\'' {
					if i+1 < len(content) && content[i+1] == '\'' {
						i++ // '' 转义
					} else {
						inSingle = false
					}
				}
			case inDouble:
				switch c {
				case '\\':
					i++ // 跳过转义字符
				case '"':
					inDouble = false
				}
			case c == '\'':
				inSingle = true
			case c == '"':
				inDouble = true
			case c == '#' && (i == 0 || content[i-1] == ' ' || content[i-1] == '\t'):
				comment = i
				i = len(content) // 注释到行尾，停止扫描
			}
		}
		if comment >= 0 {
			spans = append(spans, yamlCommentSpan{start: lineStart + comment, end: lineEnd})
		}
		code := content
		if comment >= 0 {
			code = content[:comment]
		}
		if isBlockScalarHeader(code) {
			blockIndent = indent
		}
	}
	return spans
}

// isBlockScalarHeader 报告一行（已去掉注释）是否是块标量 header：值位置以
// '|' / '>' 开头，可带 chomping/缩进指示符（如 |-, |+, |2, >2-）。指示符前
// 必须是空白，避免把 'a|' 这类普通标量误判为 header。
func isBlockScalarHeader(code []byte) bool {
	v := strings.TrimSpace(string(code))
	if v == "" {
		return false
	}
	// 定位值位置：序列项前缀（可嵌套，如 - - |）与显式文档起始。
	for {
		switch {
		case strings.HasPrefix(v, "- "), strings.HasPrefix(v, "-\t"):
			v = strings.TrimLeft(v[2:], " \t")
		case strings.HasPrefix(v, "--- "), strings.HasPrefix(v, "---\t"):
			v = strings.TrimLeft(v[4:], " \t")
		default:
			goto prefixDone
		}
	}
prefixDone:
	// 映射分隔符 ": "（值位置紧随其后）。
	if idx := lastMappingColon(v); idx >= 0 {
		v = strings.TrimLeft(v[idx+1:], " \t")
	}
	// 跳过可选锚点/标签节点属性（块标量可跟在 &anchor / !tag 之后）。
	for len(v) > 0 && (v[0] == '&' || v[0] == '!') {
		j := 1
		for j < len(v) && v[j] != ' ' && v[j] != '\t' {
			j++
		}
		v = strings.TrimLeft(v[j:], " \t")
	}
	// 值位置必须以指示符开头：普通标量值以 " |" / " >" 结尾（如
	// `message: hello |`）不是 header——误判会把随后的缩进注释当块标量正文，
	// core#373 的注释内占位符豁免随之失效（注释里的占位符照常展开/拒载）。
	if v == "" || (v[0] != '|' && v[0] != '>') {
		return false
	}
	// 指示符之后只允许 chomping（+/-）与缩进指示符（1-9），不得有其它内容
	// （如 `text: "a: |"` 这类引号内字面量）。
	for i := 1; i < len(v); i++ {
		c := v[i]
		if c == '+' || c == '-' || (c >= '1' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// lastMappingColon 返回映射分隔符 ": " 在行内的最后一个下标；-1 表示本行
// 没有映射分隔符（值位置不在映射值处）。
func lastMappingColon(s string) int {
	for i := len(s) - 2; i >= 0; i-- {
		if s[i] == ':' && (s[i+1] == ' ' || s[i+1] == '\t') {
			return i
		}
	}
	return -1
}

// yamlCorruptingValue 找出替换值里会被 YAML 静默重释的值形态：
// 返回 (特征描述, 后果说明)；干净值返回 ("", "")。判定集与 expandEnv 的
// 拦截清单一致——只拦「解析成功但值已损坏」的静默失败面（core#59；F3 补齐
// 空值/null 与前导 tag/块标量/空白面；反斜杠转义是 core#83 补的残留面；
// 前导引号与前导流集合指示符是 core#372 补的残留面）。
func yamlCorruptingValue(val string) (snippet, reason string) {
	if val == "" {
		// F3：`PORT=` + `port: ${PORT}` → `port:` 解成 null；int 0 / bool false
		// 落进字段，FieldSet 仍标记为显式提供，default 被跳过。
		return "an empty value", "YAML decodes an empty scalar as null: ints become 0 and bools become false, and FieldSet still counts the placeholder as explicitly provided so defaults are skipped"
	}
	switch val {
	case "null", "Null", "NULL", "~":
		// F3：YAML 1.2 core schema 的 null 字面量（大小写变体与 ~）。
		return "a YAML null literal", "YAML decodes it as null: ints become 0 and bools become false, and FieldSet still counts the placeholder as explicitly provided so defaults are skipped"
	}
	if strings.ContainsAny(val, "\n\r") {
		return "a line break", "YAML folds line breaks to spaces inside quoted scalars"
	}
	if val[0] == ' ' || val[0] == '\t' {
		// F3：前导空白在未引号标量里是缩进/结构的一部分（多行时甚至改变
		// 文档结构导致解析失败）；无法感知上下文 ⇒ 一律拒载。
		return "leading whitespace", "YAML treats leading whitespace as indentation or scalar structure; the value can be folded, re-indented or make the document unparseable"
	}
	if strings.HasPrefix(val, "#") {
		return "a leading '#'", "YAML parses the entire value as a comment leaving the field empty"
	}
	if val[0] == '"' || val[0] == '\'' {
		// core#372：token: ${T} + T="\"abc\"" → token: "abc"，YAML 剥掉引号，
		// 字段拿到 abc 而不是字面量（引号是用户值的一部分）；T="''" → token: ''
		// 直接变空串（数据丢失）。解析成功、值被改写、零报错 ⇒ fail-closed。
		return "a leading quote", "YAML parses it as a quoted scalar and strips the quotes (or turns an empty quote pair into an empty string), silently rewriting the literal value"
	}
	if val[0] == '[' || val[0] == '{' {
		// core#372：前导 [ / { 是流集合指示符：items: ${T} + T='["a","b"]'
		// 展开成流序列，any/[]any 字段被静默重释成列表而非字符串。
		return "a leading flow collection indicator", "YAML parses it as a flow sequence or mapping instead of a plain scalar, silently re-typing the value"
	}
	if strings.HasPrefix(val, "!") {
		// F3：`token: ${T}` + T="!foo" → YAML tag；标量被重释（文档缺失时
		// 解成空/自定义 tag），字符串字段静默变空。
		return "a leading '!'", "YAML parses it as a tag and reinterprets the scalar (the literal value is dropped or decoded as another type)"
	}
	if strings.HasPrefix(val, ">") {
		// F3：`>` 是折叠块标量指示符，后续行文本取代字面值。
		return "a leading '>'", "YAML parses it as a folded block scalar indicator, replacing the literal value with the following block text"
	}
	if strings.HasPrefix(val, "|") {
		// F3：`|` 是字面块标量指示符，值形态被改写。
		return "a leading '|'", "YAML parses it as a literal block scalar indicator, replacing the literal value with the following block text"
	}
	if strings.HasPrefix(val, "&") {
		// core#231：`token: ${TOKEN}` + TOKEN="&foo" → `token: &foo` 被解析成
		// 锚点（值为 null）；"&foo secret" 被截成 secret——解析成功但值已被
		// 重释，属于静默损坏面。
		return "a leading '&'", "YAML parses it as an anchor name: the intended literal value is dropped or rewritten (e.g. \"&foo secret\" becomes \"secret\")"
	}
	if strings.HasPrefix(val, "*") {
		// core#231：`token: ${TOKEN}` + TOKEN="*foo" → YAML 别名引用，解析
		// 成功时取值来自锚点节点而非字面量——与锚点同族的静默重释。
		return "a leading '*'", "YAML parses it as an alias to another node, silently replacing the literal value"
	}
	if strings.Contains(val, " #") {
		return "' #'", "YAML treats everything after ' #' as a comment and truncates the value"
	}
	if strings.Contains(val, "\\") {
		// 反斜杠（core#83）：替换是解码前的纯文本替换，落进**双引号标量**
		// 后 YAML 继续解释转义——`\n` 变真换行、`\t` 变制表符、`\\` 变 `\`，
		// 值被静默改写且无报错（Windows 路径 C:\temp、正则、密钥常含 `\`）。
		// 无法感知标量上下文 ⇒ 含反斜杠一律 fail-closed。
		return "a backslash", "YAML re-interprets backslash escapes inside double-quoted scalars (\\n becomes a real line break) silently rewriting the value"
	}
	return "", ""
}

// parseErr / tagErr：区分两类失败，使各入口能给出**与历史一致**的错误文案。
//
// 为什么不用一个 wrap：LoadBootstrap 的历史文案是「parse config file X: ...」与
// 「apply struct tags for config file X: ...」两条——若把二者合成一种，就无法在
// 抽出 LoadFile / Unmarshal 后仍保持既有调用方看到的文案逐字不变。
//
// 错误分类哨兵（core#139）：两个载体的 Unwrap 以多错误形态同时交出导出
// 哨兵与原始错误——调用方对 Unmarshal/LoadFile/LoadBootstrap 的返回值用
// errors.Is(err, ErrParse / ErrTagPass / ErrEnvExpand) 即可编程分流，
// 不再需要匹配文案前缀；Error() 只透传原文案，所有历史文案逐字不变。
// 严格模式的 *UnknownKeyError 走 parseErr 通道，errors.As 判定不受影响。
type parseErr struct{ err error }

func (e *parseErr) Error() string { return e.err.Error() }

func (e *parseErr) Unwrap() []error { return []error{ErrParse, e.err} }

type tagErr struct{ err error }

func (e *tagErr) Error() string { return e.err.Error() }

func (e *tagErr) Unwrap() []error { return []error{ErrTagPass, e.err} }

// envExpandErr 是 ${VAR} 注入安全拒载的分类载体（core#139）：expandEnv 对
// 会静默损坏 YAML 的替换值 fail-closed 报错，本载体给它挂 ErrEnvExpand
// 哨兵供 errors.Is 分流，Error() 透传原文案。
type envExpandErr struct{ err error }

func (e *envExpandErr) Error() string { return e.err.Error() }

func (e *envExpandErr) Unwrap() []error { return []error{ErrEnvExpand, e.err} }

// config 错误分类哨兵（core#139）。三者互斥：一次解码失败的错误链恰好挂
// 其中一个（解析线 / tag 接线线 / env 展开线），与包内既有的可编程分流面
// （严格模式 *UnknownKeyError、governance.ErrInvalidConfig）口径对齐——
// 都以 errors.Is/As 判定，不做文案前缀匹配。
var (
	// ErrParse 标记 YAML 解析失败：语法损坏、解码类型不符、env 注入值破坏
	// 标量上下文导致展开后不可解析（core#83 包装）以及严格模式未知键拒载。
	ErrParse = errors.New("config: parse error")

	// ErrTagPass 标记 tag 接线失败：ApplyEnv / FillDefaults / ValidateTags
	// 任一 pass 返回错误（range/options 越界、require 缺失、env 卫生检查）。
	ErrTagPass = errors.New("config: tag pass error")

	// ErrEnvExpand 标记 ${VAR} 注入安全拒载：env 值含换行/注释符/反斜杠等
	// 会让 YAML 静默损坏的序列，加载在解码前中止（core#59/#83 的 fail-closed）。
	ErrEnvExpand = errors.New("config: env expansion refused")
)

// unmarshalInto 是**唯一的解码线**：展开 ${VAR} → 可选严格判定 → 解码 → tag 接线。
// Unmarshal / LoadFile / LoadBootstrap 三个入口全部走它——严格模式、tag 语义、
// 错误类型只有一份实现，不会出现「某个入口漏了严格判定」这类不一致。
func unmarshalInto(data []byte, dst any, o loadOptions) error {
	expanded, err := expandEnv(data)
	if err != nil {
		return err
	}
	if err := unmarshalConfig(expanded, dst, o); err != nil {
		if wrapped := wrapEnvParseError(data, expanded, err); wrapped != nil {
			return &parseErr{err: wrapped}
		}
		return &parseErr{err: err}
	}
	if err := applyTagPasses(dst, expanded, o); err != nil {
		return &tagErr{err: err}
	}
	return nil
}

// wrapEnvParseError 在「替换前语法合法、替换后解析失败」时把 yaml 错误包装上
// env 变量名（core#83）：裸的 `yaml: found unknown escape character` 指不到是
// 哪个变量注入的坏值，排查现场与配置现场对不上。判定三步：
//  1. 原文与展开结果一致 ⇒ 本次没有发生替换，错误与 env 无关；
//  2. 严格模式的 UnknownKeyError 是键面错误，与替换无关；
//  3. 原文本身解析失败 ⇒ 错误在文件里，env 不是元凶。
//
// 三者皆否 ⇒ 展开破坏了语法，报错点名**被替换的变量**（不回显值——注入值
// 多半是密钥），并提示改走 ApplyEnvOverlay。
func wrapEnvParseError(original, expanded []byte, err error) error {
	if bytes.Equal(original, expanded) {
		return nil
	}
	var uke *UnknownKeyError
	if errors.As(err, &uke) {
		return nil
	}
	// 原文语法探测（非 nil 返回 = 不包装）：原文本身解析合法才可能是 env
	// 注入值破坏语法；原文解析失败说明错误在文件里，env 不是元凶。
	var probe yaml.Node
	if yaml.Unmarshal(original, &probe) == nil {
		var keys []string
		for _, m := range envPattern.FindAllSubmatch(original, -1) {
			name := string(m[1])
			if _, ok := os.LookupEnv(name); ok && !slices.Contains(keys, name) {
				keys = append(keys, fmt.Sprintf("${%s}", name))
			}
		}
		if len(keys) > 0 {
			slices.Sort(keys)
			return fmt.Errorf("yaml became unparseable after expanding env placeholders (%s): %w — an injected env value likely broke its scalar context; inject it via ApplyEnvOverlay instead",
				strings.Join(keys, ", "), err)
		}
	}
	return nil
}

// wrapFileError 给解码错误补上文件路径上下文。透传**整个分类载体**而非拆出
// 内层错误（core#139）：文案不变（载体的 Error() 就是内层文案），但分类载体
// 与其哨兵留在链上，调用方 errors.Is 可达 ErrParse/ErrTagPass。
func wrapFileError(path string, err error) error {
	var pe *parseErr
	if errors.As(err, &pe) {
		return pkgerrors.Wrapf(pe, "parse config file %s", path)
	}
	var te *tagErr
	if errors.As(err, &te) {
		return pkgerrors.Wrapf(te, "apply struct tags for config file %s", path)
	}
	return pkgerrors.Wrapf(err, "parse config file %s", path)
}

// wrapByteError 给解码错误补上字节级上下文（无路径）。透传整个分类载体，
// 理由同 wrapFileError（core#139）。
func wrapByteError(err error) error {
	var pe *parseErr
	if errors.As(err, &pe) {
		return pkgerrors.Wrapf(pe, "parse config")
	}
	var te *tagErr
	if errors.As(err, &te) {
		return pkgerrors.Wrapf(te, "apply struct tags")
	}
	return err
}

// Unmarshal 解码 YAML 字节 → 结构体指针：展开 ${VAR} → 可选严格判定 → tag 接线
// （ApplyEnv → FillDefaults → ValidateTags；非结构体类型跳过 tag 接线）。
//
// 这是**与路径无关**的入口：配置来自 API 下发、模板渲染产物、测试夹具时用它。
//
// 严格模式（传 WithStrict()）的错误面与文件路径版**同源**——同一套
// unmarshalConfig、同一套 *UnknownKeyError（嵌套路径 + 该层合法键清单 +
// 近似拼写建议），**不会因为来源不同而丢诊断**。
//
// ⚠️ 该接线是「yaml 优先于 env」。12-factor（env 优先于配置文件）场景请勿直接
// 复用此语义——在 yaml 填充后调用 ApplyEnvOverlay(dst)（见 overlay.go），
// env 命中即覆盖文件值（含显式零值 false/0）。
func Unmarshal(data []byte, dst any, opts ...LoadOption) error {
	if err := unmarshalInto(data, dst, newLoadOptions(opts)); err != nil {
		return wrapByteError(err)
	}
	return nil
}

// LoadFile 从**任意路径**读配置并解码——不带 etc/ 约定查找。
//
// 适用：CLI -config 任意路径、容器内镜像内固定挂载位（如 /app/plugins.yaml）、
// 部署方自定路径等**不遵循 etc/config.yaml 约定**的宿主。
//
// 严格模式（传 WithStrict()）的错误面与 LoadBootstrap 同源。
func LoadFile(path string, dst any, opts ...LoadOption) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return pkgerrors.Wrapf(err, "read config file %s", path)
	}
	if err := unmarshalInto(data, dst, newLoadOptions(opts)); err != nil {
		return wrapFileError(path, err)
	}
	return nil
}

// LoadBootstrap reads a local YAML config file, expands ${VAR} and ${VAR:default}
// environment variable placeholders, and unmarshals it into the provided struct type T.
//
// After unmarshal, the struct tag passes run in order ApplyEnv → FillDefaults →
// ValidateTags (precedence: explicit yaml value > env tag > default tag; see
// tags.go for the supported tags). Non-struct config types skip the tag passes.
//
// ⚠️ 该接线是「yaml 优先于 env」。12-factor（env 优先于配置文件）场景请勿直接
// 复用 LoadBootstrap 的语义——在 yaml 填充后调用 ApplyEnvOverlay(dst)
// （见 overlay.go），env 命中即覆盖文件值（含显式零值 false/0）。
//
// Lookup order:
//  1. etc/config.yaml — used in Docker images (renamed from config-{env}.yaml at build time)
//  2. etc/config-{envFlag}.yaml — used in local development (envFlag = "dev", "local", "prod")
//
// 可选传 WithStrict() 开启严格模式：未知键直接拒载，错误信息带嵌套路径与
// 该层合法键清单（见 strict.go）。默认仍是历史行为（未知键静默忽略）。
//
// **不遵循 etc/ 约定的宿主**请用 LoadFile（任意路径）或 Unmarshal（字节源）——
// 本函数只负责 etc/ 约定下的路径查找，解码语义与它们**同源**（unmarshalInto）。
func LoadBootstrap[T any](envFlag string, opts ...LoadOption) (*T, error) {
	filename := "etc/config.yaml"
	data, err := os.ReadFile(filename)
	if err != nil {
		filename = fmt.Sprintf("etc/config-%s.yaml", envFlag)
		data, err = os.ReadFile(filename)
		if err != nil {
			return nil, pkgerrors.Wrapf(err, "read config file etc/config.yaml or %s", filename)
		}
	}

	var cfg T
	if err := unmarshalInto(data, &cfg, newLoadOptions(opts)); err != nil {
		return nil, wrapFileError(filename, err)
	}
	return &cfg, nil
}
