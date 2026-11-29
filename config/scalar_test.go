package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// scalar_test.go 是标量解析引擎（setFromString/durationType，自
// pkg/config.SetFromString 下沉）的迁移等价回归：锁定支持面、duration
// 类型同一性判定与错误口径，防止下沉引入行为漂移。

// setString 把 raw 解析进与 want 同类型的零值字段并返回结果值。
func setString(t *testing.T, raw string, zero any) any {
	t.Helper()
	rv := reflect.New(reflect.TypeOf(zero))
	if err := setFromString(raw, rv.Elem()); err != nil {
		t.Fatalf("setFromString(%q, %s) unexpected error: %v", raw, rv.Elem().Type(), err)
	}
	return rv.Elem().Interface()
}

// setFromStringErr 对任意目标指针调 setFromString，返回错误供断言。
func setFromStringErr(t *testing.T, raw string, target any) error {
	t.Helper()
	return setFromString(raw, reflect.ValueOf(target).Elem())
}

func TestSetFromString_Scalars(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want any
		zero any
	}{
		{"string raw no trim", "  secret token  ", "  secret token  ", ""},
		{"bool true", "true", true, false},
		{"bool false", "false", false, false},
		{"int", "42", 42, 0},
		{"int64", "-9223372036854775808", int64(-9223372036854775808), int64(0)},
		{"uint8", "7", uint8(7), uint8(0)},
		{"uint64 max", "18446744073709551615", uint64(18446744073709551615), uint64(0)},
		{"float64", "3.5", 3.5, 0.0},
		{"float32", "0.25", float32(0.25), float32(0)},
		{"duration 30s", "30s", time.Duration(30 * time.Second), time.Duration(0)},
		{"duration composite", "1h30m", time.Duration(90 * time.Minute), time.Duration(0)},
		{"duration negative", "-5s", time.Duration(-5 * time.Second), time.Duration(0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := setString(t, tc.raw, tc.zero)
			if got != tc.want {
				t.Fatalf("setFromString(%q) = %v (%T), want %v (%T)", tc.raw, got, got, tc.want, tc.want)
			}
		})
	}
}

func TestSetFromString_DurationTypeIdentity(t *testing.T) {
	// 类型同一性判定：time.Duration 字段走 ParseDuration 文法，
	// 普通 int64 字段不走——「30s」对 int64 是整数非法，不是时长。
	if durationType != reflect.TypeFor[time.Duration]() {
		t.Fatalf("durationType = %v, want reflect.TypeFor[time.Duration]()", durationType)
	}
	var plain int64
	err := setFromStringErr(t, "30s", &plain)
	if err == nil || !strings.Contains(err.Error(), "整数非法") {
		t.Fatalf("plain int64 with %q: want 整数非法 error, got %v", "30s", err)
	}
}

func TestSetFromString_Slices(t *testing.T) {
	// 切片：逗号切分、逐元素去空白；**空段保留**（原 pkg 通用切片语义——
	// 丢空段是本包 tag 文法 splitCommaList 的契约，不在单源原语内）；
	// 整串空白解析为空切片（非 nil）；元素递归解析支持非 string 元素。
	got := setString(t, "a, b ,, c", []string{})
	want := []string{"a", "b", "", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("[]string parse = %#v, want %#v", got, want)
	}
	empty := setString(t, "   ", []string{}).([]string)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("blank slice parse = %#v, want empty non-nil slice", empty)
	}
	nums := setString(t, "1, 2,3", []int{})
	if !reflect.DeepEqual(nums, []int{1, 2, 3}) {
		t.Fatalf("[]int parse = %v, want [1 2 3]", nums)
	}
}

func TestSetFromString_Errors(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		target any // 已是具体指针（new(T)）
		// msgFragment 错误文案口径（原 pkg 中文短句，迁移等价的锁定面）。
		msgFragment string
	}{
		{"bad bool", "yes", new(bool), "布尔值非法"},
		{"bad duration", "30x", new(time.Duration), "时长非法"},
		{"bad int", "abc", new(int), "整数非法"},
		{"int8 overflow", "300", new(int8), "整数非法"},
		{"bad uint", "-1", new(uint), "无符号整数非法"},
		{"bad float", "abc", new(float64), "浮点数非法"},
		{"bad slice elem", "1,x", new([]int), "整数非法"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := setFromStringErr(t, tc.raw, tc.target)
			if err == nil {
				t.Fatalf("setFromString(%q, %T) = nil, want error", tc.raw, tc.target)
			}
			if !strings.Contains(err.Error(), tc.msgFragment) {
				t.Fatalf("error %q: want fragment %q", err.Error(), tc.msgFragment)
			}
		})
	}
}

func TestSetFromString_UnsupportedTypes(t *testing.T) {
	type inner struct{ X int }
	cases := []struct {
		name   string
		target any
	}{
		{"struct", new(inner)},
		{"map", new(map[string]string)},
		{"time.Time", new(time.Time)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := setFromStringErr(t, "whatever", tc.target)
			if err == nil || !strings.Contains(err.Error(), "不能从字符串解析") {
				t.Fatalf("unsupported type %T: want 不能从字符串解析 error, got %v", tc.target, err)
			}
		})
	}
}
