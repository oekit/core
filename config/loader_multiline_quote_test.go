package config

import "testing"

// multilineQuoteCfg 用于跨行引号标量回归（core#409）。
type multilineQuoteCfg struct {
	Key string `yaml:"key"`
}

// TestExpandEnv_MultilineQuotedScalarHashNotComment 回归 core#409：YAML 允许
// 引号标量跨行折叠，续行上的 " #" 在引号标量内不是注释起点——其后的 ${VAR}
// 必须照常展开。旧实现每行重置 inSingle/inDouble，续行从引号外起扫把 " #"
// 判成注释，占位符被静默跳过、解码结果保留字面 ${VAR}。
func TestExpandEnv_MultilineQuotedScalarHashNotComment(t *testing.T) {
	t.Setenv("PROBE_MULTILINE_VAR", "VALUE")

	t.Run("双引号跨行", func(t *testing.T) {
		data := []byte("key: \"line1\nline2 # tag ${PROBE_MULTILINE_VAR}\"\n")
		out := mustExpandEnv(t, data)
		if want := "key: \"line1\nline2 # tag VALUE\"\n"; out != want {
			t.Errorf("expandEnv = %q, want %q（跨行双引号标量内的 '#' 不是注释）", out, want)
		}
		var c multilineQuoteCfg
		if err := Unmarshal(data, &c); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if want := "line1 line2 # tag VALUE"; c.Key != want {
			t.Errorf("Key = %q, want %q", c.Key, want)
		}
	})

	t.Run("单引号跨行", func(t *testing.T) {
		data := []byte("key: 'line1\nline2 # tag ${PROBE_MULTILINE_VAR}'\n")
		out := mustExpandEnv(t, data)
		if want := "key: 'line1\nline2 # tag VALUE'\n"; out != want {
			t.Errorf("expandEnv = %q, want %q（跨行单引号标量内的 '#' 不是注释）", out, want)
		}
		var c multilineQuoteCfg
		if err := Unmarshal(data, &c); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if want := "line1 line2 # tag VALUE"; c.Key != want {
			t.Errorf("Key = %q, want %q", c.Key, want)
		}
	})
}

// TestExpandEnv_MultilineQuotedScalarClosesOnContinuationLine 对照：引号在续行
// 闭合后，同一续行上的行尾 " #" 仍是注释（引号状态跨行跟踪也须在闭合处收口），
// 紧跟其后的普通注释行同理保持跳过。
func TestExpandEnv_MultilineQuotedScalarClosesOnContinuationLine(t *testing.T) {
	t.Setenv("PROBE_MULTILINE_VAR2", "") // 空值：占位符若被误当正文会触发拒载
	data := []byte("key: \"line1\nline2\" # ${PROBE_MULTILINE_VAR2}\n# doc ${PROBE_MULTILINE_VAR2}\n")
	out, err := expandEnv(data)
	if err != nil {
		t.Fatalf("引号闭合后的行尾注释与后续注释行不得展开/拒载: %v", err)
	}
	if want := string(data); string(out) != want {
		t.Errorf("expandEnv = %q, want %q（注释占位符保留原文）", string(out), want)
	}
}
