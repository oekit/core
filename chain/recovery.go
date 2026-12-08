package chain

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"
)

// PanicError 是 Recovery 把下游 panic 转换出的错误。
type PanicError struct {
	// Value 是 panic 的原始值。
	Value any
	// Stack 是 panic 时的调用栈（debug.Stack）。
	Stack string
}

func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v", e.Value) }

// Unwrap 返回 panic 值中的 error（panic 值不是 error 时返回 nil）。
//
// 这是「error 身份不丢」的机制所在（#207）：业务侧 handler 常以
// panic(err) 表达不可恢复错误（err 往往是业务哨兵），经 Recovery /
// Timeout 收编成 *PanicError 后，没有 Unwrap 就等于把 error 拍平成
// 纯文本——调用方 errors.Is(err, ErrX) / errors.As 全部失效。
// 补上后 errors.Is / errors.As 可穿透 *PanicError 直达原始错误，
// handler panic(哨兵) 与 return 哨兵在调用方判定上等价。
//
// 纪律与 pkg/errors.PanicError 的 Unwrap 同源（#381 panic→error 收编
// 战役：panic 值是 error 时身份必须透传）；形态差异仅指本包
// stdlib-only、不能引 pkg/errors 复用其实现，**不是**丢身份的借口——
// 故此处以一行 Unwrap 对齐同一契约。
func (e *PanicError) Unwrap() error {
	if err, ok := e.Value.(error); ok {
		return err
	}
	return nil
}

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
// 不影响原始 panic 的错误返回（见 reportIsolated 的说明）。
//
// 钩子另有**时间上界**（core#311）：默认预算 DefaultReporterTimeout（2s），
// 超预算即放弃等待并留痕（本次 panic 未进监控后端）。这是「上报后端挂起
// 不能把 500 响应一起拖死」的保证——此前钩子与请求 goroutine 同步内联
// 执行，只有 panic 隔离、没有时间上界，panic 风暴叠加上报后端抖动时
// reporter 会从观测面劣化为故障放大器。钩子拿到的是**脱离取消**的 ctx
// （请求 ctx 在 handler 返回后即取消，钩子刚起步就被掐断＝最需要它的
// 时刻反而上报不出去），ctx 的值（trace_id 等）照常透传。
// 用 WithPanicReporterTimeout 调整预算；传 0 = 显式无预算（等钩子自然返回）。
//
// 与 middleware/chainmw.WithRecoveryReporter 的差异：那边参数是
// *PanicError 且带 logx 日志；本包为了保持零依赖与既有调用面不做统一
// （改签名对显式声明函数类型的调用方是编译期破坏）。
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
// 缺省（未传本选项）为 DefaultReporterTimeout（2s）。
func WithPanicReporterTimeout(d time.Duration) RecoveryOption {
	return func(c *recoveryConfig) { c.reporterTimeout = d }
}

// reportIsolated 在 panic 隔离下调用钩子（core#135 单源：chain 包内所有
// 「钩子自身可能 panic」的调用点——Recovery 的上报与 Timeout 的迟到 panic
// 上报——共用这一个隔离壳，参数形态差异由调用点闭包包一层；「钩子自身
// panic 会打死进程」的论证只留这一份）。
//
// 为什么必须有隔离：Recovery 的 report 调用发生在**已经 recover 过的 defer
// 闭包内部**——该闭包里再 panic，同级的其他 defer 已经执行完毕，没有任何
// recover 会接住它 ⇒ **整个进程退出**。而钩子恰恰是最可能 panic 的
// 代码（第三方监控 SDK、序列化 req 失败、并发 map 写入等）。
// middleware/chainmw 的同名钩子早有 reportIsolated，本包这个原始实现漏了。
//
// 隔离后钩子自身的失败**静默丢弃**：本包是零依赖的框架无关契约包（只依赖
// 标准库），没有日志后端可写。需要观测「reporter 自己也挂了」请改用
// middleware/chainmw（它有 logx 可记 reporter_panic）。这里优先级明确：
// 保住进程 > 记录钩子失败。
func reportIsolated(report func()) {
	defer func() { _ = recover() }()
	report()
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
					pv := PanicError{Value: r, Stack: string(debug.Stack())}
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
