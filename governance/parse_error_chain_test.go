package governance

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestParse_KeepsJSONErrorChain 回归 core#118：Parse 此前用 `%v` 把
// json.Unmarshal 的错误链拍平成纯文本——*json.SyntaxError /
// *json.UnmarshalTypeError 不可 errors.As，UnmarshalTypeError 自带的
// Struct/Field 结构化定位全部丢失，运维工具只能正则扒非契约文案分流
// （"of type map[string]int" 随版本/字段变动即断；kitx#70 同构换仓复发）。
// 修后双 `%w`：ErrInvalidConfig 哨兵与 json 错误同时在链上，errors.Is /
// errors.As 双双可判定。
func TestParse_KeepsJSONErrorChain(t *testing.T) {
	// 语法损坏：SyntaxError 必须可 As——分流到「JSON 语法坏了」这一类
	_, err := Parse([]byte(`{"retry":`))
	var synErr *json.SyntaxError
	if !errors.As(err, &synErr) {
		t.Fatalf("Parse(malformed json): errors.As(*json.SyntaxError) = false, err = %v", err)
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("ErrInvalidConfig 哨兵不得因双 %%w 丢失, err = %v", err)
	}

	// 类型不符：UnmarshalTypeError 必须可 As——Value/Struct/Field 结构化定位
	_, err = Parse([]byte(`{"timeout_ms":{"svc":"not-a-number"}}`))
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) {
		t.Fatalf("Parse(type mismatch): errors.As(*json.UnmarshalTypeError) = false, err = %v", err)
	}
	if typeErr.Value != "string" {
		t.Errorf("UnmarshalTypeError.Value = %q, want \"string\"", typeErr.Value)
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("type mismatch 路径同样要保住 ErrInvalidConfig 哨兵, err = %v", err)
	}

	// 文案形态不回退：既有消费方按「invalid config: <原始错误>」前缀匹配的
	// 面不能破坏（双 %w 与 %v 的文案逐字一致，只差错误链深度）
	if !strings.HasPrefix(err.Error(), "governance: invalid config: ") {
		t.Errorf("错误文案前缀变了, got %q", err.Error())
	}
}

// TestParse_TrailingGarbageKeepsJSONErrorChain 尾随非法 JSON 曾丢失原始
// json 错误链（只报「unexpected trailing data」），errors.As(*json.SyntaxError)
// 不可判定；现用双 %w 保留 *json.SyntaxError 与 ErrInvalidConfig，同时不破坏
// 既有双解码契约（尾随合法 JSON 值/尾随空白的行为不变，core#deep-1223）。
func TestParse_TrailingGarbageKeepsJSONErrorChain(t *testing.T) {
	_, err := Parse([]byte(`{"timeout_ms":{"svc":100}} trailing`))
	if err == nil {
		t.Fatal("尾随非法 JSON 必须拒载")
	}
	var synErr *json.SyntaxError
	if !errors.As(err, &synErr) {
		t.Fatalf("Parse(trailing garbage): errors.As(*json.SyntaxError) = false, err = %v", err)
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("尾随非法 JSON 路径丢失 ErrInvalidConfig 哨兵, err = %v", err)
	}
	if !strings.Contains(err.Error(), "unexpected trailing data") {
		t.Errorf("错误应保留尾随数据说明, got %q", err.Error())
	}

	// 尾随合法 JSON 值：仍按既有严格口径拒载（无 json 语法错误）。
	_, err = Parse([]byte(`{"timeout_ms":{"svc":100}} {}`))
	if err == nil || !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("尾随第二个 JSON 值 err = %v, want ErrInvalidConfig", err)
	}
	if !strings.Contains(err.Error(), "unexpected trailing data") {
		t.Errorf("尾随 JSON 值错误说明变了, got %q", err.Error())
	}

	// 尾随空白仍是合法配置（io.EOF 判定）。
	if _, err := Parse([]byte("{\"timeout_ms\":{\"svc\":100}} \n\t")); err != nil {
		t.Fatalf("尾随空白不应被拒载: %v", err)
	}
}
