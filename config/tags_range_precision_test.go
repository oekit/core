package config

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

// validateRangeProbe 构造单字段结构体跑一遍 ValidateTags，返回校验错误。
func validateRangeProbe(t *testing.T, typ reflect.Type, set func(reflect.Value), tag string) error {
	t.Helper()
	st := reflect.StructOf([]reflect.StructField{{
		Name: "V",
		Type: typ,
		Tag:  reflect.StructTag(`range:"` + tag + `"`),
	}})
	inst := reflect.New(st)
	set(inst.Elem().Field(0))
	return ValidateTags(inst.Interface())
}

// TestValidateTags_RangeInt64ExactBoundary 回归审计 F8：int64/uint64 值此前
// 先转 float64 再比较，超过 2^53 后相邻整数被舍入成同一个 float——边界内的
// 值与边界外的值无法区分（2^53+1 被舍入成 2^53，`[0,9007199254740992]`
// 误放行；uint64 最大值同理）。现在整数分支按位宽直接比较。
func TestValidateTags_RangeInt64ExactBoundary(t *testing.T) {
	int64Type := reflect.TypeOf(int64(0))
	uint64Type := reflect.TypeOf(uint64(0))
	cases := []struct {
		name      string
		typ       reflect.Type
		val       any
		tag       string
		wantErr   bool
		wantValue string // 报错必须用原值十进制文本，不得科学计数法
	}{
		{
			name:      "int64 2^53+1 exceeds 2^53 upper bound",
			typ:       int64Type,
			val:       int64(1<<53) + 1,
			tag:       "[0,9007199254740992]",
			wantErr:   true,
			wantValue: "9007199254740993",
		},
		{
			name:    "int64 2^53 at upper bound",
			typ:     int64Type,
			val:     int64(1 << 53),
			tag:     "[0,9007199254740992]",
			wantErr: false,
		},
		{
			name:      "int64 min below -max low bound",
			typ:       int64Type,
			val:       int64(math.MinInt64),
			tag:       "[-9223372036854775807,]",
			wantErr:   true,
			wantValue: "-9223372036854775808",
		},
		{
			name:    "int64 -max at low bound",
			typ:     int64Type,
			val:     int64(math.MinInt64 + 1),
			tag:     "[-9223372036854775807,]",
			wantErr: false,
		},
		{
			name:      "uint64 max exceeds max-1 upper bound",
			typ:       uint64Type,
			val:       uint64(math.MaxUint64),
			tag:       "[0,18446744073709551614]",
			wantErr:   true,
			wantValue: "18446744073709551615",
		},
		{
			name:    "uint64 max-1 at upper bound",
			typ:     uint64Type,
			val:     uint64(math.MaxUint64 - 1),
			tag:     "[0,18446744073709551614]",
			wantErr: false,
		},
		{
			name:      "uint64 2^53+1 exceeds 2^53 upper bound",
			typ:       uint64Type,
			val:       uint64(1<<53) + 1,
			tag:       "[0,9007199254740992]",
			wantErr:   true,
			wantValue: "9007199254740993",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRangeProbe(t, tc.typ, func(fv reflect.Value) {
				switch v := tc.val.(type) {
				case int64:
					fv.SetInt(v)
				case uint64:
					fv.SetUint(v)
				}
			}, tc.tag)
			if tc.wantErr && err == nil {
				t.Fatalf("value %v tag %q: expected out-of-range error", tc.val, tc.tag)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("value %v tag %q: unexpected error: %v", tc.val, tc.tag, err)
			}
			if tc.wantErr {
				if !strings.Contains(err.Error(), tc.wantValue) {
					t.Errorf("error must format the original value text %q (no scientific notation), got %v", tc.wantValue, err)
				}
				if strings.Contains(err.Error(), "e+") || strings.Contains(err.Error(), "e-") {
					t.Errorf("error value must not use scientific notation, got %v", err)
				}
			}
		})
	}
}

// TestValidateTags_RangeIntegerFractionalBounds 整数字段的小数边界语义保持
// 不变（1.5 这类边界仍按几何大小比较；不走 float64 只意味着整数侧精确）。
func TestValidateTags_RangeIntegerFractionalBounds(t *testing.T) {
	int64Type := reflect.TypeOf(int64(0))
	if err := validateRangeProbe(t, int64Type, func(fv reflect.Value) { fv.SetInt(100) }, "(0,100.5]"); err != nil {
		t.Errorf("100 in (0,100.5] should pass: %v", err)
	}
	if err := validateRangeProbe(t, int64Type, func(fv reflect.Value) { fv.SetInt(100) }, "[1.5,99.5]"); err == nil {
		t.Error("100 outside [1.5,99.5] must be rejected")
	}
	if err := validateRangeProbe(t, int64Type, func(fv reflect.Value) { fv.SetInt(2) }, "[1.5,2]"); err != nil {
		t.Errorf("2 at inclusive upper 2 in [1.5,2] should pass: %v", err)
	}
	// 分数文法不是既有 range 文法：不得因精确比较路径换实现而悄悄放行。
	if err := validateRangeProbe(t, int64Type, func(fv reflect.Value) { fv.SetInt(1) }, "[0,1/2]"); err == nil {
		t.Error("fraction bound \"1/2\" must stay invalid (numeric bound grammar unchanged)")
	}
}

// TestValidateTags_RangeDurationExactBoundary Duration 底层是 int64：极大
// 时长（>2^53 ns，约 104 天）此前同样经 float64 丢精度。按 int64 精确比较
// 后，超界 1ns 必须报错，且错误文本仍用 Duration.String 形态。
func TestValidateTags_RangeDurationExactBoundary(t *testing.T) {
	durType := reflect.TypeOf(time.Duration(0))
	// 2^53 ns（约 104 天）本身精确可表示；2^53+1 ns 在 float64 里被舍入回
	// 2^53——旧实现把两者当同一个值，超界 1ns 静默放行。
	limit := time.Duration(1 << 53)
	tag := "[0," + limit.String() + "]"
	if err := validateRangeProbe(t, durType, func(fv reflect.Value) { fv.SetInt(int64(limit)) }, tag); err != nil {
		t.Fatalf("duration exactly at upper bound should pass: %v", err)
	}
	over := limit + 1
	err := validateRangeProbe(t, durType, func(fv reflect.Value) { fv.SetInt(int64(over)) }, tag)
	if err == nil {
		t.Fatal("duration 2^53+1ns must exceed upper bound 2^53ns (float64 rounded both to 2^53)")
	}
	if !strings.Contains(err.Error(), over.String()) {
		t.Errorf("duration error must use Duration.String text %q, got %v", over.String(), err)
	}
	if strings.Contains(err.Error(), "e+") || strings.Contains(err.Error(), "e-") {
		t.Errorf("duration error must not use scientific notation, got %v", err)
	}
}
