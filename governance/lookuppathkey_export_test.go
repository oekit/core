package governance

import "testing"

// TestLookupPathKeyExported 泛型导出面的行为钉（core#269）：降级链语义
// 与 lookupPolicyKey 一致（METHOD:path → path → 段前缀逐档 → 空键），
// 返回命中的配置键。
func TestLookupPathKeyExported(t *testing.T) {
	t.Parallel()

	m := map[string]int{
		"GET:/order":  1,
		"/order/list": 2,
		"/order":      3,
		"":            4,
		"POST:/op":    5,
	}
	if v, k, ok := LookupPathKey(m, "GET", "/order"); !ok || v != 1 || k != "GET:/order" {
		t.Fatalf("精确键: v=%d k=%q ok=%v", v, k, ok)
	}
	if v, _, ok := LookupPathKey(m, "POST", "/order"); !ok || v != 3 {
		t.Fatalf("裸 path 键应命中 /order: v=%d ok=%v", v, ok)
	}
	if v, k, ok := LookupPathKey(m, "GET", "/order/list"); !ok || v != 2 || k != "/order/list" {
		t.Fatalf("精确键优先于前缀: v=%d k=%q", v, k)
	}
	// 前缀档：/order/sub/deep 沿「/」段逐档回退，每段**先试 method 限定键**
	// 再试裸 path 键——"/order" 段的 "GET:/order"（v=1）先于裸 "/order"（v=3）命中。
	if v, k, ok := LookupPathKey(m, "GET", "/order/sub/deep"); !ok || v != 1 || k != "GET:/order" {
		t.Fatalf("段前缀回退（method 限定优先）: v=%d k=%q ok=%v", v, k, ok)
	}
	// 无 method 限定键时裸 path 键命中。
	if v, k, ok := LookupPathKey(m, "PATCH", "/order/sub/deep"); !ok || v != 3 || k != "/order" {
		t.Fatalf("裸 path 键回退: v=%d k=%q ok=%v", v, k, ok)
	}
	// 空键兜底。
	if v, k, ok := LookupPathKey(m, "GET", "/other"); !ok || v != 4 || k != "" {
		t.Fatalf("空键兜底: v=%d k=%q ok=%v", v, k, ok)
	}
}
