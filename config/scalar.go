package config

// 标量解析引擎：字符串按 reflect.Kind 解析落位的包内单源。
// 治理审计「配置双轨」项第一步——自 github.com/oekit/pkg/config 下沉，
// 本包不再 import 该包；公开 API 零变化（唯一消费方是本包的
// setScalarFromString / validateRangeField / envSettableType）。

import (
	"reflect"
	"strconv"
	"strings"
	"time"

	pkgerrors "github.com/oekit/pkg/errors"
)

// durationType 是 time.Duration 的 reflect.Type。Duration 与普通 int64
// 同 kind，识别「这个字段是不是时长字段」须按类型同一性判定——标量解析
// （setFromString）、range 文法（validateRangeField）与 env 可赋值判定
// （envSettableType）共用这一份答案（core#129 单源意图不变；单源点自
// pkg/config.DurationType 下沉为包内私有）。
var durationType = reflect.TypeFor[time.Duration]()

// setFromString 按目标字段类型把字符串解析后写入 fv——「字符串按
// reflect.Kind 解析落位」的包内单源原语。
//
// 治理审计「配置双轨」项第一步：原 github.com/oekit/pkg/config 的公开原语
// SetFromString **逐字下沉**为本包私有（pkg 侧 Load/Redact 面全矩阵零调用
// 方，随 pkg/config 包裁剪退役，见 oekit/pkg 同波 PR）。core#129 的单源
// 意图不变——单源点从跨仓 import 收进本包，实现与错误口径与原 pkg 逐字
// 等价（含 duration 的类型同一性识别）。
//
// 支持面：string（原文写入，**不裁剪**——口令/token 的首尾空白是合法内容，
// 裁剪与否由调用方按自己的契约决定）、bool、各宽度 int/uint/float、
// time.Duration（按类型同一性识别，走 time.ParseDuration 文法）、以及切片
// （逗号切分、逐元素去首尾空白后按元素类型递归解析）。其余类型报错，
// 不做静默猜测。
//
// 错误文案沿用原 pkg 口径的中文短句（「布尔值非法 %q」等）；调用方可按需
// 再包一层自己的前缀（setScalarFromString 即如此接线）。
func setFromString(raw string, fv reflect.Value) error {
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(raw)
		return nil
	case reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return pkgerrors.Wrapf(err, "布尔值非法 %q", raw)
		}
		fv.SetBool(b)
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if fv.Type() == durationType {
			d, err := time.ParseDuration(raw)
			if err != nil {
				return pkgerrors.Wrapf(err, "时长非法 %q（如 30s/5m）", raw)
			}
			fv.SetInt(int64(d))
			return nil
		}
		n, err := strconv.ParseInt(raw, 10, fv.Type().Bits())
		if err != nil {
			return pkgerrors.Wrapf(err, "整数非法 %q", raw)
		}
		fv.SetInt(n)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(raw, 10, fv.Type().Bits())
		if err != nil {
			return pkgerrors.Wrapf(err, "无符号整数非法 %q", raw)
		}
		fv.SetUint(n)
		return nil
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(raw, fv.Type().Bits())
		if err != nil {
			return pkgerrors.Wrapf(err, "浮点数非法 %q", raw)
		}
		fv.SetFloat(f)
		return nil
	case reflect.Slice:
		raw = strings.TrimSpace(raw)
		if raw == "" {
			fv.Set(reflect.MakeSlice(fv.Type(), 0, 0))
			return nil
		}
		parts := strings.Split(raw, ",")
		out := reflect.MakeSlice(fv.Type(), 0, len(parts))
		for _, p := range parts {
			elem := reflect.New(fv.Type().Elem()).Elem()
			if err := setFromString(strings.TrimSpace(p), elem); err != nil {
				return err
			}
			out = reflect.Append(out, elem)
		}
		fv.Set(out)
		return nil
	}
	return pkgerrors.Newf("类型 %s 不能从字符串解析", fv.Type())
}
