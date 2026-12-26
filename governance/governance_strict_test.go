package governance

import (
	"errors"
	"strings"
	"testing"
)

// TestParse_RejectsUnknownFields 回归审计 F14：治理模板此前用宽松
// json.Unmarshal，字段拼错（timeoutms / backoffms）静默落成零值——超时保护
// 与退避策略静默失效，运维只会看到「配置已下发」。现在未知字段拒载，
// 错误仍挂 ErrInvalidConfig 且点名坏字段。
func TestParse_RejectsUnknownFields(t *testing.T) {
	cases := map[string]string{
		"root typo timeoutms":    `{"timeoutms":{"svc":100}}`,
		"nested typo backoffms":  `{"retry":{"svc:Method":{"max_attempts":3,"backoffms":50}}}`,
		"nested typo minrequest": `{"circuit_breaker":{"svc":{"error_rate_threshold":0.5,"minrequest":100}}}`,
		"limiter typo":           `{"limiter":{"POST:/order":{"rates":100}}}`,
	}
	for name, data := range cases {
		cfg, err := Parse([]byte(data))
		if err == nil {
			t.Fatalf("%s: 未知字段必须拒载，得到 cfg=%+v", name, cfg)
		}
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: error must carry ErrInvalidConfig, got %v", name, err)
		}
		if !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: error should name the unknown field, got %v", name, err)
		}
	}
}

// TestParse_RejectsNegativeMinRequests 熔断的 MinRequests 为负没有语义
// （统计窗口永远达不到），此前静默放行；现与 rate/open_ms 同口径拒载。
func TestParse_RejectsNegativeMinRequests(t *testing.T) {
	_, err := Parse([]byte(`{"circuit_breaker":{"svc":{"error_rate_threshold":0.5,"min_requests":-1}}}`))
	if err == nil {
		t.Fatal("negative min_requests must be rejected")
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("error must carry ErrInvalidConfig, got %v", err)
	}
	if !strings.Contains(err.Error(), "min_requests") {
		t.Errorf("error should name min_requests, got %v", err)
	}

	// 0 合法（策略级默认由消费方决定），正数合法——不得误伤。
	for _, ok := range []string{
		`{"circuit_breaker":{"svc":{"error_rate_threshold":0.5,"min_requests":0}}}`,
		`{"circuit_breaker":{"svc":{"error_rate_threshold":0.5,"min_requests":100}}}`,
	} {
		if _, err := Parse([]byte(ok)); err != nil {
			t.Errorf("valid min_requests template rejected: %v", err)
		}
	}
}

// TestParse_RejectsTopLevelNull 回归 core#374：JSON 字面量 null 解码进结构体
// 不报错，曾静默返回空配置（version 被补成 1、Validate 全绿）——治理模板被
// 整体清空（限流/熔断/超时全失效）。null 及其他顶层非 object 与空串/垃圾同
// 口径：按 ErrInvalidConfig 拒载。
func TestParse_RejectsTopLevelNull(t *testing.T) {
	for _, data := range []string{"null", " null ", "null\n", "[]", `"x"`, "123", "true"} {
		cfg, err := Parse([]byte(data))
		if err == nil {
			t.Fatalf("Parse(%q) 必须拒载，却得到 cfg=%+v, err=nil", data, cfg)
		}
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("Parse(%q) err = %v, want ErrInvalidConfig", data, err)
		}
	}
}

// TestParse_SchemaVersion schema version 缺省为 1；显式 1 合法；未知版本
// （更高版本可能是新字段语义、负数是拼写事故）一律拒载——不静默按 v1
// 解释未知语义。
func TestParse_SchemaVersion(t *testing.T) {
	cfg, err := Parse([]byte(`{"timeout_ms":{"svc":100}}`))
	if err != nil {
		t.Fatalf("缺省 version 模板应合法: %v", err)
	}
	if cfg.Version != 1 {
		t.Errorf("缺省 version = %d, want 1", cfg.Version)
	}

	cfg, err = Parse([]byte(`{"version":1,"timeout_ms":{"svc":100}}`))
	if err != nil || cfg.Version != 1 {
		t.Fatalf("version=1: cfg=%+v err=%v", cfg, err)
	}

	for _, v := range []string{`{"version":2}`, `{"version":-1}`, `{"version":999}`} {
		_, err := Parse([]byte(v))
		if err == nil {
			t.Fatalf("%s: unknown schema version must be rejected", v)
		}
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: error must carry ErrInvalidConfig, got %v", v, err)
		}
		if !strings.Contains(err.Error(), "version") {
			t.Errorf("%s: error should name version, got %v", v, err)
		}
	}
}

// TestStore_KeepsSchemaVersion 深拷贝不得丢 version（NewStore/Update 都走
// deepCopyConfig）：版本参与模板语义判定，拷贝丢字段会让 Store 里的快照
// 与 Parse 结果不一致。
func TestStore_KeepsSchemaVersion(t *testing.T) {
	s := NewStore(&Config{Version: 1, TimeoutMs: map[string]int{"svc": 100}})
	if got := s.Load().Version; got != 1 {
		t.Errorf("initial Version = %d, want 1", got)
	}
	cfg, err := Parse([]byte(`{"version":1,"timeout_ms":{"svc":200}}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	s.Update(cfg)
	if got := s.Load().Version; got != 1 {
		t.Errorf("updated Version = %d, want 1", got)
	}
}
