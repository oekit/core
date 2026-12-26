package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// TestExpandEnv_RejectsYAMLCorruptingValues 回归审计 F3：${VAR} 文本替换
// 发生在 YAML 解码前、无法感知标量上下文，以下值形态会让「解析成功但值已
// 静默损坏」——空串/null/~ 解成 null（int→0、bool→false，且 FieldSet 仍
// 把占位符当显式提供，default 被跳过）；前导 !/>/|/&/*/#/空白 会把标量
// 重释为 tag / 块标量 / 锚点 / 别名 / 注释；换行在双引号标量里被折叠。
// 全部必须 fail-closed，且报错点名变量与值形态（不回显值本身）。
func TestExpandEnv_RejectsYAMLCorruptingValues(t *testing.T) {
	cases := []struct {
		name        string
		val         string
		wantSnippet string
	}{
		{"empty", "", "an empty value"},
		{"yaml null", "null", "a YAML null literal"},
		{"yaml Null", "Null", "a YAML null literal"},
		{"yaml NULL", "NULL", "a YAML null literal"},
		{"yaml tilde", "~", "a YAML null literal"},
		{"leading tag", "!foo", "a leading '!'"},
		{"leading folded scalar", ">foo", "a leading '>'"},
		{"leading literal scalar", "|foo", "a leading '|'"},
		{"leading anchor", "&foo", "a leading '&'"},
		{"leading alias", "*foo", "a leading '*'"},
		{"leading comment", "#foo", "a leading '#'"},
		{"leading space", "  secret", "leading whitespace"},
		{"leading tab", "\tsecret", "leading whitespace"},
		{"line break", "a\nb", "a line break"},
		{"carriage return", "a\rb", "a line break"},
		// core#372：前导引号（成对闭合时 YAML 剥引号 / '' 变空串）与前导
		// 流集合指示符（字符串被重释成列表或映射）同属静默改写面。
		{"leading double quote", `"abc"`, "a leading quote"},
		{"leading single quote pair", `''`, "a leading quote"},
		{"leading single quoted value", `'abc'`, "a leading quote"},
		{"leading flow sequence", `["a","b"]`, "a leading flow collection indicator"},
		{"leading flow mapping", `{"a":1}`, "a leading flow collection indicator"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BLACKLIST_PROBE", tc.val)
			out, err := expandEnv([]byte("token: ${BLACKLIST_PROBE}\n"))
			if err == nil {
				t.Fatalf("env value %q must fail closed, expanded=%q", tc.val, out)
			}
			if !errors.Is(err, ErrEnvExpand) {
				t.Errorf("error must carry ErrEnvExpand, got %v", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "BLACKLIST_PROBE") {
				t.Errorf("error must name the env var, got %v", err)
			}
			if !strings.Contains(msg, tc.wantSnippet) {
				t.Errorf("error must describe value shape %q, got %v", tc.wantSnippet, err)
			}
			if strings.Contains(tc.val, "secret") && strings.Contains(msg, "secret") {
				t.Errorf("error must not echo the env value, got %v", err)
			}
		})
	}
}

// TestExpandEnv_RejectsEmptyAndNullBeforeFieldSet 钉住审计的连锁损伤：旧行为
// `PORT=null` + `default:"8080"` 解码成 0，且 FieldSet 把 `port:` 视为显式
// 提供，default 被跳过——调用方拿到 0 而不是报错。现在在展开阶段即拒载。
func TestExpandEnv_RejectsEmptyAndNullBeforeFieldSet(t *testing.T) {
	type cfg struct {
		Port int `yaml:"port" default:"8080"`
	}
	for _, val := range []string{"", "null", "~"} {
		t.Setenv("PORT", val)
		var c cfg
		err := Unmarshal([]byte("port: ${PORT}\n"), &c)
		if err == nil {
			t.Fatalf("PORT=%q must fail closed, got Port=%d", val, c.Port)
		}
		if c.Port != 0 {
			t.Errorf("PORT=%q: corrupted value leaked into field: %d", val, c.Port)
		}
	}
}

// TestExpandEnv_RejectsTagLikeStringValue 字符串字段同样拒载：`T=!foo` 旧
// 行为解析成空串（tag 被丢弃），值静默丢失。
func TestExpandEnv_RejectsTagLikeStringValue(t *testing.T) {
	t.Setenv("T", "!foo")
	var cfg envExpandCfg
	err := Unmarshal([]byte("token: ${T}\n"), &cfg)
	if err == nil {
		t.Fatalf("tag-like env value must fail closed, got Token=%q", cfg.Token)
	}
	if cfg.Token != "" {
		t.Errorf("corrupted value leaked into field: %q", cfg.Token)
	}
}

// TestExpandEnv_NormalValuesStillExpand 对照：数字、普通字符串、值中间的空格、
// 中间 `#`、URL、尾随空白都不是前导特殊形态，必须继续替换（黑名单只拦
// 「解码前无法安全区分上下文」的形态，不误伤常规配置值）。
func TestExpandEnv_NormalValuesStillExpand(t *testing.T) {
	cases := []struct {
		name string
		val  string
	}{
		{"number", "8080"},
		{"plain", "abc"},
		{"internal spaces", "abc def ghi"},
		{"hash inside word", "a#b"},
		{"url", "postgres://user:pass@host:5432/db"},
		{"trailing spaces", "abc  "},
		{"leading-zero number", "007"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NORMAL_PROBE", tc.val)
			out, err := expandEnv([]byte("token: ${NORMAL_PROBE}\n"))
			if err != nil {
				t.Fatalf("normal value %q must keep expanding, got %v", tc.val, err)
			}
			if want := "token: " + tc.val + "\n"; string(out) != want {
				t.Errorf("expandEnv = %q, want %q", out, want)
			}
		})
	}
}

// TestExpandEnv_DefaultFallbackUnchanged 缺省值场景行为不变（回归）：未设置
// 且无 default → 保留占位符；未设置且有 default（含空 default）→ 用 default。
// 黑名单只作用于「env 实际有值」的替换面。
func TestExpandEnv_DefaultFallbackUnchanged(t *testing.T) {
	_ = os.Unsetenv("EMPTY_DEFAULT_PROBE")
	_ = os.Unsetenv("NO_DEFAULT_PROBE")
	_ = os.Unsetenv("WITH_DEFAULT_PROBE")

	if out := mustExpandEnv(t, []byte("x: ${NO_DEFAULT_PROBE}\n")); out != "x: ${NO_DEFAULT_PROBE}\n" {
		t.Errorf("unset without default must preserve placeholder, got %q", out)
	}
	if out := mustExpandEnv(t, []byte("x: ${WITH_DEFAULT_PROBE:8080}\n")); out != "x: 8080\n" {
		t.Errorf("unset with default must use default, got %q", out)
	}
	if out := mustExpandEnv(t, []byte("x: ${EMPTY_DEFAULT_PROBE:}\n")); out != "x: \n" {
		t.Errorf("unset with empty default must expand to empty (default path, not env value), got %q", out)
	}
}
