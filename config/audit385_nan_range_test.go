package config

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

// TestValidateTags_FloatRangeRejectsNaN 钉住 core#385：range 浮点校验对 NaN
// 显式判越界（NaN 与任何比较均为 false，此前恒判「在区间内」静默放行）。
func TestValidateTags_FloatRangeRejectsNaN(t *testing.T) {
	cases := []struct {
		name    string
		tag     string
		val     float64
		wantErr bool
	}{
		{"NaN in [0,1]", "[0,1]", math.NaN(), true},
		{"NaN in (0,1)", "(0,1)", math.NaN(), true},
		{"NaN in [0,1)", "[0,1)", math.NaN(), true},
		{"NaN in (,10]", "(,10]", math.NaN(), true},
		{"NaN in [10,)", "[10,)", math.NaN(), true},
		{"positive Inf in [0,1]", "[0,1]", math.Inf(1), true},
		{"negative Inf in [0,1]", "[0,1]", math.Inf(-1), true},
		{"finite in range", "[0,1]", 0.5, false},
		{"lower boundary inclusive", "[0,1]", 0, false},
		{"upper boundary inclusive", "[0,1]", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			typ := reflect.StructOf([]reflect.StructField{{
				Name: "V",
				Type: reflect.TypeOf(float64(0)),
				Tag:  reflect.StructTag(`range:"` + tc.tag + `"`),
			}})
			inst := reflect.New(typ)
			inst.Elem().Field(0).SetFloat(tc.val)
			err := ValidateTags(inst.Interface())
			if tc.wantErr && err == nil {
				t.Fatalf("value %v tag %q: expected out-of-range error", tc.val, tc.tag)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("value %v tag %q: unexpected error: %v", tc.val, tc.tag, err)
			}
			if tc.wantErr && err != nil {
				if !strings.Contains(err.Error(), "out of range") {
					t.Errorf("error should mention out of range, got: %v", err)
				}
				if !strings.Contains(err.Error(), `"V"`) {
					t.Errorf("error should carry field path, got: %v", err)
				}
				if math.IsNaN(tc.val) && !strings.Contains(err.Error(), "NaN") {
					t.Errorf("error should show value NaN, got: %v", err)
				}
			}
		})
	}
}

// TestValidateTags_NaNInjectionPathsRejected 钉住 issue 复现的三条注入路径：
// 直接构造 NaN、env=NaN（ParseFloat 成功）、yaml .nan（yaml.v3 原生解码）——
// 最终值均须被 ValidateTags 的 [0,1] 约束拒绝。
func TestValidateTags_NaNInjectionPathsRejected(t *testing.T) {
	type Cfg struct {
		Ratio float64 `yaml:"ratio" env:"AUDIT385_RATIO" range:"[0,1]"`
	}

	t.Run("direct NaN", func(t *testing.T) {
		c := Cfg{Ratio: math.NaN()}
		if err := ValidateTags(&c); err == nil {
			t.Fatal("ValidateTags with direct NaN passed [0,1] constraint")
		}
	})

	t.Run("env NaN", func(t *testing.T) {
		t.Setenv("AUDIT385_RATIO", "NaN")
		var c Cfg
		if err := ApplyEnv(&c); err != nil {
			t.Fatalf("ApplyEnv(NaN) unexpected error: %v", err)
		}
		if !math.IsNaN(c.Ratio) {
			t.Fatalf("ApplyEnv(NaN) ratio = %v, want NaN", c.Ratio)
		}
		if err := ValidateTags(&c); err == nil {
			t.Fatal("ValidateTags after ApplyEnv(NaN) passed [0,1] constraint")
		}
	})

	t.Run("yaml .nan", func(t *testing.T) {
		var c Cfg
		// Unmarshal 解码后自动跑 tag 校验（ValidateTags），修复前 NaN 穿透
		// 校验返回 nil；修复后必须在解码入口直接报越界错误。
		err := Unmarshal([]byte("ratio: .nan\n"), &c)
		if err == nil {
			t.Fatalf("Unmarshal(.nan) = nil, want range validation error (ratio=%v)", c.Ratio)
		}
		if !strings.Contains(err.Error(), "out of range") {
			t.Errorf("Unmarshal(.nan) error should mention out of range, got: %v", err)
		}
		if !strings.Contains(err.Error(), `"Ratio"`) {
			t.Errorf("Unmarshal(.nan) error should carry field path Ratio, got: %v", err)
		}
	})
}
