package chain

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	pkgerrors "github.com/oekit/pkg/errors"
)

// PanicError 是 Recovery 把下游 panic 转换出的错误——全矩阵唯一 panic 载体
// pkg/errors.PanicError 的类型别名（Stack 为 []byte，Error() 文案带 panic
// 值类型段 "panic: <类型>: <值>"）。本包不再自持第二份载体。
type PanicError = pkgerrors.PanicError

// RecoveryOption 配置 Recovery 中间件。
type RecoveryOption func(*recoveryConfig)

type recoveryConfig struct {
	reporter func(ctx context.Context, req any, pv PanicError)
	// reporterTimeout 是上报钩子的时间预算（core#311）。
	// 零值 = 显式无预算（等钩子自然返回，与本字段引入前逐字一致）。
	reporterTimeout time.Duration
}

// WithPanicReporter 注入监控上报钩子（transport 无关版；panic 转换为
// PanicError 后回调）。hertz 侧对接 Sentry 等可在此桥接。
//
// 钩子在**panic 隔离**下被调用：钩子内部 panic 被吞掉、本次上报丢弃，
// 不影响原始 panic 的错误返回（见 RunReporter 的说明）。
//
// 钩子另有**时间上界**（core#311）：默认预算 DefaultReporterTimeout（1s），
// 超预算即放弃等待并留痕（本次 panic 未进监控后端）。这是「上报后端挂起
// 不能把 500 响应一起拖死」的保证——此前钩子与请求 goroutine 同步内联
// 执行，只有 panic 隔离、没有时间上界，panic 风暴叠加上报后端抖动时
// reporter 会从观测面劣化为故障放大器。钩子拿到的是**脱离取消**的 ctx
// （请求 ctx 在 handler 返回后即取消，钩子刚起步就被掐断＝最需要它的
// 时刻反而上报不出去），ctx 的值（trace_id 等）照常透传。
// 用 WithPanicReporterTimeout 调整预算；传 0 = 显式无预算（等钩子自然返回）。
//
// 与 middleware/chainmw.WithRecoveryReporter 的差异：那边参数是
// *PanicError 且带 logx 日志；本包载体类型已与 pkg/errors.PanicError
// 单源（别名），仅上报钩子签名保持本包自己的形态。
func WithPanicReporter(fn func(ctx context.Context, req any, pv PanicError)) RecoveryOption {
	return func(c *recoveryConfig) { c.reporter = fn }
}

// WithPanicReporterTimeout 调整上报钩子的时间预算（core#311）。
//
// d > 0：钩子最多被等待 d（超预算即放弃等待并留痕）；
// d == 0：**显式无预算**——等钩子自然返回（与本选项引入前的既有行为逐字
// 一致，供「上报必须完成、宁可拖慢响应」的调用方显式选择；与同包
// Timeout(0)「显式无超时」口径同构）；
// d < 0：构造期 panic（fail-loud，AGENTS.md「Option 非法值总则①」）——
// 负值只可能来自上游计算错误。
//
// 缺省（未传本选项）为 DefaultReporterTimeout（1s）。
func WithPanicReporterTimeout(d time.Duration) RecoveryOption {
	return func(c *recoveryConfig) { c.reporterTimeout = d }
}

// Recovery 返回 panic 恢复中间件：下游 panic 被转换为 *PanicError 返回，
// 链不中断（调用方拿到 error 而非进程崩溃）。
func Recovery(opts ...RecoveryOption) Middleware {
	cfg := &recoveryConfig{reporterTimeout: DefaultReporterTimeout}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.reporterTimeout < 0 {
		panic(fmt.Sprintf(
			"chain.Recovery: 负值上报预算 %v（fail-loud，core#311）——负值只会来自上游计算错误；"+
				"0 表示显式无预算（等钩子自然返回），正值为预算",
			cfg.reporterTimeout,
		))
	}
	return func(next Handler) Handler {
		return func(ctx context.Context, req any) (resp any, err error) {
			defer func() {
				if r := recover(); r != nil {
					pv := PanicError{Value: r, Stack: debug.Stack()}
					if cfg.reporter != nil {
						runReporter(ctx, "chain.recovery", cfg.reporterTimeout, func(rctx context.Context) {
							cfg.reporter(rctx, req, pv)
						})
					}
					resp, err = nil, &pv
				}
			}()
			resp, err = next(ctx, req)
			// 下游以 *PanicError **形式返回**（例如下游中间的 Timeout 已把 panic
			// 收编成错误再往上抛）⇒ 同样走上报钩子，与「直接 panic」的路径
			// 口径一致（否则这类 panic 不会出现在 Sentry 等上报里）。
			// core#194：errors.As 而非精确断言——被任何中间件 %w 包装后
			// （Timeout 收编再 wrap、日志再包一层）精确断言静默失效，
			// 上报钩子漏掉这类 panic。
			var pe *PanicError
			if errors.As(err, &pe) && cfg.reporter != nil {
				runReporter(ctx, "chain.recovery", cfg.reporterTimeout, func(rctx context.Context) {
					cfg.reporter(rctx, req, *pe)
				})
			}
			return resp, err
		}
	}
}
