package chain

import (
	"context"
	"log/slog"
	"time"
)

// DefaultReporterTimeout 是 panic 上报钩子的默认时间预算（core#311）。
//
// 取 1s 的理由：本仓对「探测/兜底类默认值 ≤10s」有全仓纪律（AGENTS.md
// 「超时默认值」），而上报钩子属于探测/兜底类——它的作用是让 panic 可观测，
// 不是参与请求时序。1s 已是正常 Sentry/Datadog 导出（毫秒级）的三个数量级
// 余量，又能让「上报后端挂起」不至于把 500 响应一起拖死。
//
// ⚠️ 与 middleware/chainmw 的缺省预算**同值**（middleware#406）：链路双端
// 复用同一形态，两仓口径不得分叉（core#311 与 middleware/chainmw#406 是同一
// 缺陷类）。
const DefaultReporterTimeout = time.Second

// ReporterOutcome 是一次上报尝试的结果载荷（core#311）。
//
// 上报钩子自身 panic 是**可观测事件**（不是静默失败）：hook 是第三方监控
// SDK 的代码，恰是最可能 panic 的地方。core/chain 是不含日志后端的契约包、没有日志
// 后端可写（panic 被静默丢弃），而 middleware/chainmw 有 logx、要把这次
// panic 记进日志 ⇒ panic 载荷必须**回传给调用方**，由调用方按自己的日志面
// 处置。
//
// 本类型即为此而存在：让「panic 隔离 + 时间上界」这条契约在 org 内只有
// 一份实现，两端只是日志面不同。
type ReporterOutcome struct {
	// Panicked 表示上报钩子自身 panic（已被隔离，原始 panic 未逃逸）。
	Panicked bool
	// Value 是 panic 的原始值（Panicked 为 true 时有效）。
	Value any
}

// RunReporter 在**panic 隔离 + 时间预算**下执行上报钩子，返回是否在预算内
// 完成与本次尝试的结果载荷（core#311）。
//
// 解决的问题：上报钩子此前与请求 goroutine 同步内联执行（Recovery 的 defer
// 内、Timeout 的 select 分支内），只有 panic 隔离、**没有时间上界**——
// 注入的 reporter 典型实现是 Sentry/Datadog 导出器，后端网络挂起（无内部
// 超时、代理黑洞）时，每一个 panic 请求都要等 reporter 返回才能写出 500。
// 叠加 PanicError 携带完整 stack 的序列化开销，故障场景（下游 panic 风暴 +
// 上报后端抖动）里 reporter 从观测面劣化为新的故障放大器，还占着 worker。
//
// 语义：
//   - report 为 nil：直接返回 (true, 零值)（无钩子可跑，视为完成）；
//   - budget > 0：钩子在独立 goroutine 中执行，最多等待 budget；超时则
//     **放弃等待**并返回 (false, 零值)——钩子 goroutine 继续跑到自然结束
//     （Go 无法强杀 goroutine），但等待方不再被它拖住；
//   - budget == 0：**显式无预算**，等钩子自然返回（与本函数引入前的既有
//     行为逐字一致，供需要「上报必须完成」的调用方显式选择；与同包
//     Timeout(0)「显式无超时」口径同构）；
//   - budget < 0：非法（由构造期的 Option 校验拦下，见
//     WithPanicReporterTimeout）。
//
// 钩子自身 panic 被隔离（不逃逸、不打死进程），载荷经 ReporterOutcome 回传
// 交给调用方按自己的日志面处置。
//
// 隔离是**单源**的（core#135 单源 + core#311 合并）：chain 包内所有
// 「钩子自身可能 panic」的调用点——Recovery 的上报与 Timeout 的迟到 panic
// 上报——共用本函数这一个隔离壳（参数形态差异由调用点闭包包一层）；
// 「钩子自身 panic 会打死进程」的论证只留这一份。
//
// 为什么必须有隔离：Recovery 的 report 调用发生在**已经 recover 过的 defer
// 闭包内部**——该闭包里再 panic，同级的其他 defer 已经执行完毕，没有任何
// recover 会接住它 ⇒ **整个进程退出**。而钩子恰恰是最可能 panic 的
// 代码（第三方监控 SDK、序列化 req 失败、并发 map 写入等）。
// middleware/chainmw 的同名钩子早有 reportIsolated，本包这个原始实现漏了。
//
// 隔离后钩子自身的失败在本包**静默丢弃**（本包是框架无关契约包，
// 只依赖标准库与 pkg/errors（panic 载体单源），没有日志后端可写）；需要观测「reporter 自己也挂了」请改用
// middleware/chainmw（它有 logx 可记 reporter_panic）或直接消费本函数回传
// 的 ReporterOutcome。这里优先级明确：保住进程 > 记录钩子失败。
//
// 为什么本包用裸 goroutine 而非 concurrency/async：core/chain 是框架无关
// 契约包（只依赖标准库与 pkg/errors），不引 concurrency；该 goroutine 自带
// recover，与同包 Timeout 的下游 goroutine 同一形态。
func RunReporter(report func(), budget time.Duration) (completed bool, out ReporterOutcome) {
	if report == nil {
		return true, ReporterOutcome{}
	}
	ch := make(chan ReporterOutcome, 1)
	go func() {
		o := ReporterOutcome{}
		defer func() {
			if rp := recover(); rp != nil {
				o.Panicked = true
				o.Value = rp
			}
			// 缓冲 channel：调用方超时放弃后本发送不阻塞（钩子仍在后台跑完）。
			ch <- o
		}()
		report()
	}()
	if budget <= 0 {
		// budget == 0 是「显式无预算」（等钩子自然返回）；budget < 0 在
		// 构造期已被 Option 校验拦下（这里只是兜底不 panic）。
		o := <-ch
		return true, o
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case o := <-ch:
		return true, o
	case <-timer.C:
		return false, ReporterOutcome{}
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

// runReporter 是本包 Recovery / Timeout 两条上报路径的**单源调用面**
// （core#311）。
//
// 两侧都经它出口 ⇒「panic 隔离 + 时间上界 + 脱离取消的 ctx」三条契约不会
// 在两个包之间分叉（core#311 与 middleware/chainmw#406 是同一缺陷类）。
//
// component 只用于留痕时的日志字段（"chain.recovery" / "chain.timeout"）。
//
// 钩子自身 panic 的处置：本包无日志后端 ⇒ 按既有口径
// 静默丢弃（见 RunReporter 的隔离说明）；有日志面的消费方
// （middleware/chainmw）直接用 RunReporter 取 ReporterOutcome 自己记。
func runReporter(ctx context.Context, component string, budget time.Duration, report func(context.Context)) {
	if report == nil {
		return
	}
	completed, _ := RunReporter(func() { report(detachedReporterCtx(ctx)) }, budget)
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
// 走 stdlib slog（与本包 Timeout 的迟到 panic 默认出口同款：core/chain 不引 logx
// 零依赖的框架无关契约包，没有 logx 可写）。
func logReporterTimeout(component string, budget time.Duration) {
	slog.Default().With("component", component).Warn(
		"[panic] 上报钩子超过时间预算，已放弃等待（本次 panic 未进入监控后端）",
		"timeout", budget.String(),
	)
}
