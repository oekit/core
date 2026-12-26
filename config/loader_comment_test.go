package config

import (
	"errors"
	"os"
	"testing"
)

// TestExpandEnv_SkipsPlaceholderInComment 回归 core#373：YAML 注释不参与解码，
// 注释里的 ${VAR} 占位符保留原文——不替换，也不因该变量的值含黑名单形态
// （空串/反斜杠等）触发整份配置拒载。
type commentCfg struct {
	Port int `yaml:"port"`
}

func TestExpandEnv_SkipsPlaceholderInFullLineComment(t *testing.T) {
	t.Setenv("PROBE_COMMENT_VAR", "") // 显式置空：正文占位符会触发拒载
	data := []byte("# set PROBE_COMMENT_VAR via ${PROBE_COMMENT_VAR} in k8s\nport: 8080\n")
	var c commentCfg
	if err := Unmarshal(data, &c); err != nil {
		t.Fatalf("注释里的占位符不得触发拒载（ErrEnvExpand=%v）: %v", errors.Is(err, ErrEnvExpand), err)
	}
	if c.Port != 8080 {
		t.Errorf("Port = %d, want 8080", c.Port)
	}
}

func TestExpandEnv_SkipsPlaceholderInCommentOnBackslashValue(t *testing.T) {
	t.Setenv("PROBE_COMMENT_VAR2", `C:\temp`) // 反斜杠：正文占位符的黑名单面
	data := []byte("# see ${PROBE_COMMENT_VAR2} docs\nport: 8080\n")
	var c commentCfg
	if err := Unmarshal(data, &c); err != nil {
		t.Fatalf("注释里的占位符（值含反斜杠）不得触发拒载: %v", err)
	}
	if c.Port != 8080 {
		t.Errorf("Port = %d, want 8080", c.Port)
	}
}

func TestExpandEnv_SkipsPlaceholderInInlineCommentOnly(t *testing.T) {
	t.Setenv("PROBE_COMMENT_VAR3", "")
	// 行尾注释里的占位符跳过，正文里的同名占位符照常展开/拒载。
	out := mustExpandEnv(t, []byte("port: 8080 # ${PROBE_COMMENT_VAR3}\n"))
	want := "port: 8080 # ${PROBE_COMMENT_VAR3}\n"
	if out != want {
		t.Errorf("expandEnv = %q, want %q（注释占位符保留原文）", out, want)
	}

	// 正文占位符仍按 fail-closed 拒载（黑名单不被注释跳过逻辑削弱）。
	var c commentCfg
	if err := Unmarshal([]byte("port: ${PROBE_COMMENT_VAR3}\n"), &c); err == nil {
		t.Fatal("正文里的空值占位符仍必须拒载")
	}
}

func TestExpandEnv_CommentDetectionRespectsQuotesAndBlockScalars(t *testing.T) {
	t.Setenv("PROBE_QUOTED_HASH", "abc")
	// 双引号标量里的 '#' 不是注释：占位符照常展开。
	out := mustExpandEnv(t, []byte("token: \"#${PROBE_QUOTED_HASH}\"\n"))
	if want := "token: \"#abc\"\n"; out != want {
		t.Errorf("quoted '#' must not start a comment: got %q, want %q", out, want)
	}

	// 块标量内容行里的 '#' 是正文不是注释：占位符照常展开。
	out = mustExpandEnv(t, []byte("script: |\n  # ${PROBE_QUOTED_HASH}\n"))
	if want := "script: |\n  # abc\n"; out != want {
		t.Errorf("block scalar content '#' must not start a comment: got %q, want %q", out, want)
	}

	// 对照：普通注释行里的占位符不展开。
	out = mustExpandEnv(t, []byte("script: |\n  echo hi\n# ${PROBE_QUOTED_HASH}\n"))
	if want := "script: |\n  echo hi\n# ${PROBE_QUOTED_HASH}\n"; out != want {
		t.Errorf("top-level comment placeholder must stay verbatim: got %q, want %q", out, want)
	}
}

func TestExpandEnv_CommentPlaceholderKeepsTrailingContent(t *testing.T) {
	_ = os.Unsetenv("PROBE_UNSET_IN_COMMENT")
	// 注释占位符保留后，后续行的正文占位符仍被正确展开（索引推进不丢字节）。
	t.Setenv("PROBE_REAL_VALUE", "9090")
	out := mustExpandEnv(t, []byte("# doc ${PROBE_UNSET_IN_COMMENT}\nport: ${PROBE_REAL_VALUE}\n"))
	want := "# doc ${PROBE_UNSET_IN_COMMENT}\nport: 9090\n"
	if out != want {
		t.Errorf("expandEnv = %q, want %q", out, want)
	}
}
