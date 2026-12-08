package chain

import (
	"context"
	"log/slog"
	"time"
)

// DefaultReporterTimeout 是 panic 上报钩子的默认时间预算（core#311）。
//
// 取 2s 的理由：本仓对「探测/兜底类默认值 ≤10s」有全仓纪律（AGENTS.md
// 「超时默认值」），而上报钩子属于探测/兜底类——它的作用是让 panic 可观测，
// 不是参与请求时序。2s 足以覆盖一次正常的 Sentry/Datadog 导出，又能让
// 「上报后端挂起」不至于把 500 响应一起拖死。
const DefaultReporterTimeout = 2 * time.Second

// RunReporter 在**panic 隔离 + 时间预算**下执行上报钩子，返回是否在预算内
// 完成（core#311）。
//
// 解决的问题：上报钩子此前与请求 goroutine 同步内联执行（Recovery 的 defer
// 内、Timeout 的 select 分支内），只有 panic 隔离、**没有时间上界**——
// 注入的 reporter 典型实现是 Sentry/Datadog 导出器，后端网络挂起（无内部
// 超时、代理黑洞）时，每一个 panic 请求都要等 reporter 返回才能写出 500。
// 叠加 PanicError 携带完整 stack 的序列化开销，故障场景（下游 panic 风暴 +
// 上报后端抖动）里 reporter 从观测面劣化为新的故障放大器，还占着 worker。
//
// 语义：
//   - report 为 nil：直接返回 true（无钩子可跑，视为完成）；
//   - budget > 0：钩子在独立 goroutine 中执行，最多等待 budget；超时则
//     **放弃等待**并返回 false（钩子 goroutine 继续跑到自然结束——Go 无法
//     强杀 goroutine，但等待方不再被它拖住）；
//   - budget <= 0：**显式无预算**，等钩子自然返回（与本函数引入前的既有
//     行为逐字一致，供需要「上报必须完成」的调用方显式选择；与同包
//     Timeout(0)「显式无超时」口径同构）。
//
// panic 隔离由 reportIsolated 单源承担（core#135）：钩子自身 panic 被吞掉、
// 本次上报丢弃，不影响原始 panic 的错误返回。
//
// 为什么本包用裸 goroutine 而非 concurrency/async：core/chain 是零依赖的
// 框架无关契约包（只依赖标准库），不能引 concurrency；该 goroutine 自带
// recover（reportIsolated），与同包 Timeout 的下游 goroutine 同一形态。
func RunReporter(report func(), budget time.Duration) bool {
	if report == nil {
		return true
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		reportIsolated(report)
	}()
	if budget <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// detachedReporterCtx 派生一个**脱离取消**的 ctx 给上报钩子（core#311）。
//
// 为什么必须脱离：请求 ctx 在 handler 返回后即被取消（hertz 侧随响应写出
// 结束），而上报钩子现在跑在独立 goroutine 里——若沿用请求 ctx，钩子刚
// 起步就撞上「ctx 已取消」，上报在真正发出前就被掐断（这正是「panic 风暴
// + 上报后端抖动」时最需要它的时刻）。
//
// context.WithoutCancel 保留 ctx 的**值**（trace_id 等照常透传给钩子），
// 只去掉取消信号与 deadline。钩子自身的超时由 RunReporter 的预算兜底。
func detachedReporterCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

// runReporter 在 panic 隔离 + 时间预算下调用上报钩子，并在超预算时留痕
// （core#311）。
//
// 这是本包 Recovery / Timeout 两条上报路径的**单源调用面**：两侧都经它
// 出口 ⇒ 「panic 隔离 + 时间上界 + 脱离取消的 ctx」三条契约不会在两个
// 包之间分叉（core#311 与 middleware/chainmw#406 是同一缺陷类）。
//
// component 只用于留痕时的日志字段（"chain.recovery" / "chain.timeout"）。
func runReporter(ctx context.Context, component string, budget time.Duration, report func(context.Context)) {
	if report == nil {
		return
	}
	completed := RunReporter(func() { report(detachedReporterCtx(ctx)) }, budget)
	if !completed {
		logReporterTimeout(component, budget)
	}
}

// logReporterTimeout 留下「上报钩子超预算被放弃」的痕迹（core#311）。
//
// 为什么必须有痕迹：钩子被放弃 ⇒ 这次 panic **没有进监控后端**。若再
// 静默丢弃，故障现场就只剩「500 响应慢」这一个假象，真实原因（上报后端
// 挂起）完全不可见——与「reporter 自身 panic 被静默丢弃」不同，这里丢的是
// **观测数据本身**，必须留痕。
//
// 走 stdlib slog（与本包 Timeout 的迟到 panic 默认出口同款：core/chain 是
// 零依赖的框架无关契约包，没有 logx 可写）。
func logReporterTimeout(component string, budget time.Duration) {
	slog.Default().With("component", component).Warn(
		"[panic] 上报钩子超过时间预算，已放弃等待（本次 panic 未进入监控后端）",
		"timeout", budget.String(),
	)
}
