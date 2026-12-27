package config

import (
	"errors"
	"testing"
)

// TestExpandEnv_CommentAfterPlainScalarEndingWithPipe 回归：普通标量行以
// " |" 结尾（如 message: hello |）不是块标量 header（isBlockScalarHeader
// 注释承诺「值位置以 '|' / '>' 开头」）。误判会让随后的缩进注释行被当成
// 块标量正文 —— core#373 的「注释内占位符跳过替换、不触发拒载」豁免
// 随之失效：注释里提到的 ${VAR} 仍被展开，变量值含黑名单形态（空串/反斜杠）
// 时整份配置被拒载（错误文案指向一个正文里并不存在的值）。
func TestExpandEnv_CommentAfterPlainScalarEndingWithPipe(t *testing.T) {
	t.Setenv("PROBE_COMMENT_PIPE_VAR", "")
	data := []byte("message: hello |\n  # note ${PROBE_COMMENT_PIPE_VAR} here\nport: 8080\n")
	var c struct {
		Message string `yaml:"message"`
		Port    int    `yaml:"port"`
	}
	if err := Unmarshal(data, &c); err != nil {
		t.Fatalf("普通标量后的缩进注释不得触发拒载（ErrEnvExpand=%v）: %v", errors.Is(err, ErrEnvExpand), err)
	}
	if c.Message != "hello |" {
		t.Errorf("Message = %q, want %q", c.Message, "hello |")
	}
	if c.Port != 8080 {
		t.Errorf("Port = %d, want 8080", c.Port)
	}

	// 反斜杠值同理（黑名单另一形态）
	t.Setenv("PROBE_COMMENT_PIPE_VAR2", `C:\temp`)
	data2 := []byte("note: a >\n  # see ${PROBE_COMMENT_PIPE_VAR2}\nport: 8080\n")
	var c2 struct {
		Note string `yaml:"note"`
		Port int    `yaml:"port"`
	}
	if err := Unmarshal(data2, &c2); err != nil {
		t.Fatalf("普通标量（> 结尾）后的缩进注释不得触发拒载: %v", err)
	}
	if c2.Note != "a >" || c2.Port != 8080 {
		t.Errorf("decode = %+v, want Note=\"a >\" Port=8080", c2)
	}
}

// TestExpandEnv_BlockScalarHeaderStillTracked 防回归：真正块标量 header
// （含锚点/标签、序列项）仍须被识别 —— 正文里的 '#' 是块标量内容不是注释，
// 其中占位符照常展开。
func TestExpandEnv_BlockScalarHeaderStillTracked(t *testing.T) {
	t.Setenv("PROBE_BLOCK_BODY_VAR", "abc")
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "script: |\n  # ${PROBE_BLOCK_BODY_VAR}\n", "script: |\n  # abc\n"},
		{"anchor", "script: &s |\n  # ${PROBE_BLOCK_BODY_VAR}\n", "script: &s |\n  # abc\n"},
		{"tag", "script: !!str >-\n  # ${PROBE_BLOCK_BODY_VAR}\n", "script: !!str >-\n  # abc\n"},
		{"sequence", "items:\n  - |\n    # ${PROBE_BLOCK_BODY_VAR}\n", "items:\n  - |\n    # abc\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := expandEnv([]byte(tc.in))
			if err != nil {
				t.Fatalf("expandEnv error: %v", err)
			}
			if string(out) != tc.want {
				t.Errorf("expandEnv = %q, want %q", string(out), tc.want)
			}
		})
	}
}
