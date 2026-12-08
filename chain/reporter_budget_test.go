package chain_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oekit/core/chain"
)

// ---------------------------------------------------------------------------
// core#311：panic 上报钩子的时间上界
// ---------------------------------------------------------------------------

// TestRecovery_SlowReporter_DoesNotBlockResponse 钉住核心契约：慢 reporter
// （sleep 远超预算）**不得**拖住请求路径——500 必须照常写回。
//
// 缺陷成因（core#311）：reportIsolated 只做 panic 隔离、没有时间上界，钩子
// 与请求 goroutine 同步内联执行。上报后端挂起时，每一个 panic 请求都要等
// reporter 返回才能写出 500——panic 风暴 + 上报后端抖动 ⇒ reporter 从观测面
// 劣化为故障放大器。
func TestRecovery_SlowReporter_DoesNotBlockResponse(t *testing.T) {
	const budget = 100 * time.Millisecond
	reporterDone := make(chan struct{})

	h := chain.Finalize(
		func(context.Context, any) (any, error) { panic("downstream-boom") },
		chain.Recovery(
			chain.WithPanicReporterTimeout(budget),
			chain.WithPanicReporter(func(context.Context, any, chain.PanicError) {
				// 比预算长一个数量级：钩子仍在跑时请求路径必须已经返回。
				time.Sleep(2 * time.Second)
				close(reporterDone)
			}),
		),
	)

	start := time.Now()
	_, err := h(context.Background(), "req")
	elapsed := time.Since(start)

	if elapsed > budget+500*time.Millisecond {
		t.Fatalf("慢 reporter 拖住了请求路径：耗时 %v，预算 %v——500 响应必须不受 reporter 拖累", elapsed, budget)
	}
	var pe *chain.PanicError
	if !errors.As(err, &pe) {
		t.Fatalf("原始 panic 仍应转成 *PanicError 返回，实得 %v", err)
	}
	if pe.Value != "downstream-boom" {
		t.Fatalf("PanicError.Value = %v，want downstream-boom", pe.Value)
	}
	// 钩子仍在后台跑（Go 无法强杀 goroutine），但**等待方已放行**。
	select {
	case <-reporterDone:
	case <-time.After(3 * time.Second):
		t.Fatal("钩子 goroutine 未自然结束")
	}
}

// TestRecovery_SlowReporter_TimeoutHasTrace 钉住「超时丢弃有留痕」：
// 上报钩子被放弃 ⇒ 这次 panic **没有进监控后端**，必须留下可见痕迹，
// 否则故障现场只剩「500 响应慢」这一个假象。
func TestRecovery_SlowReporter_TimeoutHasTrace(t *testing.T) {
	var buf bytes.Buffer
	var logMu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &logMu}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := chain.Finalize(
		func(context.Context, any) (any, error) { panic("slow-boom") },
		chain.Recovery(
			chain.WithPanicReporterTimeout(50*time.Millisecond),
			chain.WithPanicReporter(func(context.Context, any, chain.PanicError) {
				time.Sleep(1 * time.Second)
			}),
		),
	)

	if _, err := h(context.Background(), "req"); err == nil {
		t.Fatal("应返回 *PanicError")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		logMu.Lock()
		out := buf.String()
		logMu.Unlock()
		if strings.Contains(out, "上报钩子超过时间预算") {
			if !strings.Contains(out, "chain.recovery") {
				t.Fatalf("留痕应带 component=chain.recovery 便于过滤，实得日志：%s", out)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("超预算丢弃必须有可见留痕，实得日志：%q", out)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRecovery_FastReporter_ZeroBehaviorChange 钉住「正常 reporter 零行为
// 变化」：快钩子照旧被调用，且在请求返回**之前**完成（原有同步语义保持）。
func TestRecovery_FastReporter_ZeroBehaviorChange(t *testing.T) {
	var called atomic.Int32
	var completedBeforeReturn atomic.Bool

	h := chain.Finalize(
		func(context.Context, any) (any, error) { panic("fast-boom") },
		chain.Recovery(
			chain.WithPanicReporter(func(context.Context, any, chain.PanicError) {
				called.Add(1)
			}),
		),
	)

	_, err := h(context.Background(), "req")
	completedBeforeReturn.Store(called.Load() == 1)

	if called.Load() != 1 {
		t.Fatalf("快 reporter 应被调用恰好 1 次，实得 %d", called.Load())
	}
	if !completedBeforeReturn.Load() {
		t.Fatal("快 reporter 必须在请求返回前完成（正常路径零行为变化）")
	}
	var pe *chain.PanicError
	if !errors.As(err, &pe) {
		t.Fatalf("应返回 *PanicError，实得 %v", err)
	}
}

// TestRecovery_ReporterTimeout_ZeroMeansNoBudget 钉住「0 = 显式无预算」：
// 传 0 时等钩子自然返回（与本选项引入前逐字一致），与 Timeout(0)「显式
// 无超时」口径同构。
func TestRecovery_ReporterTimeout_ZeroMeansNoBudget(t *testing.T) {
	var done atomic.Bool
	h := chain.Finalize(
		func(context.Context, any) (any, error) { panic("zero-boom") },
		chain.Recovery(
			chain.WithPanicReporterTimeout(0),
			chain.WithPanicReporter(func(context.Context, any, chain.PanicError) {
				time.Sleep(150 * time.Millisecond)
				done.Store(true)
			}),
		),
	)

	if _, err := h(context.Background(), "req"); err == nil {
		t.Fatal("应返回 *PanicError")
	}
	if !done.Load() {
		t.Fatal("预算为 0 时必须等钩子自然返回（显式无预算）")
	}
}

// TestRecovery_ReporterTimeout_NegativePanics 钉住 fail-loud：负值预算在
// 构造期 panic（AGENTS.md「Option 非法值总则①」）。
func TestRecovery_ReporterTimeout_NegativePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("负值上报预算必须在构造期 panic（fail-loud）")
		}
	}()
	chain.Recovery(chain.WithPanicReporterTimeout(-time.Second))
}

// TestRecovery_ReporterGetsDetachedContext 钉住「钩子拿到脱离取消的 ctx」：
// 超时路径/请求返回后请求 ctx 即被取消，钩子若沿用它就会刚起步就被掐断
// ——最需要它的时刻反而上报不出去。ctx 的**值**必须照常透传。
func TestRecovery_ReporterGetsDetachedContext(t *testing.T) {
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "trace-42")

	var (
		mu          sync.Mutex
		seenValue   any
		canceled    bool
		reporterRan = make(chan struct{})
	)

	h := chain.Finalize(
		func(context.Context, any) (any, error) { panic("detach-boom") },
		chain.Recovery(
			chain.WithPanicReporter(func(rctx context.Context, _ any, _ chain.PanicError) {
				mu.Lock()
				seenValue = rctx.Value(ctxKey{})
				canceled = rctx.Err() != nil
				mu.Unlock()
				close(reporterRan)
			}),
		),
	)

	cancelCtx, cancel := context.WithCancel(ctx)
	h(cancelCtx, "req")
	cancel() // 请求结束：请求 ctx 此刻被取消

	select {
	case <-reporterRan:
	case <-time.After(2 * time.Second):
		t.Fatal("reporter 未被调用")
	}

	mu.Lock()
	defer mu.Unlock()
	if canceled {
		t.Fatal("reporter 拿到的 ctx 必须是脱离取消的（否则请求一返回上报就被掐断）")
	}
	if seenValue != "trace-42" {
		t.Fatalf("reporter ctx 的值必须照常透传，实得 %v（want trace-42）", seenValue)
	}
}

// TestTimeout_LatePanicReporter_SlowDoesNotBlock 钉住 Timeout 侧同型契约
// （core#311 的 Timeout 镜像面）：慢的迟到上报钩子不得拖住超时返回路径。
func TestTimeout_LatePanicReporter_SlowDoesNotBlock(t *testing.T) {
	const budget = 100 * time.Millisecond
	h := chain.Finalize(
		func(context.Context, any) (any, error) {
			time.Sleep(80 * time.Millisecond)
			panic("late-slow-boom")
		},
		chain.Timeout(
			20*time.Millisecond,
			chain.WithLatePanicReporterTimeout(budget),
			chain.WithLatePanicReporter(func(context.Context, *chain.PanicError) {
				time.Sleep(2 * time.Second)
			}),
		),
	)

	start := time.Now()
	_, err := h(context.Background(), "req")
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时路径应返回 DeadlineExceeded，实得 %v", err)
	}
	if elapsed > budget+500*time.Millisecond {
		t.Fatalf("慢迟到 reporter 拖住了超时返回：耗时 %v，预算 %v", elapsed, budget)
	}
}

// TestRunReporter_Contract 直接钉住导出原语的契约（core#311）：
// nil 钩子视为完成；超预算返回 false；panic 隔离不逃逸且载荷回传。
func TestRunReporter_Contract(t *testing.T) {
	if completed, out := chain.RunReporter(nil, time.Millisecond); !completed || out.Panicked {
		t.Fatalf("nil 钩子应视为完成（completed=true, 未 panic），实得 completed=%v panicked=%v", completed, out.Panicked)
	}
	if completed, _ := chain.RunReporter(func() {}, time.Second); !completed {
		t.Fatal("快钩子应在预算内完成（返回 true）")
	}
	if completed, _ := chain.RunReporter(func() { time.Sleep(500 * time.Millisecond) }, 20*time.Millisecond); completed {
		t.Fatal("超预算钩子应返回 false")
	}
	// panic 隔离：钩子自身 panic 不得逃逸（否则打死调用方 goroutine），
	// 且载荷必须回传（有日志面的消费方据此记 reporter_panic）。
	completed, out := chain.RunReporter(func() { panic("reporter-boom") }, time.Second)
	if !completed {
		t.Fatal("panic 钩子仍算完成（隔离后本次上报丢弃）")
	}
	if !out.Panicked {
		t.Fatal("panic 钩子的结果载荷必须标记 Panicked（供日志面记 reporter_panic）")
	}
	if out.Value != "reporter-boom" {
		t.Fatalf("panic 载荷应原样回传，实得 %v", out.Value)
	}
}

// TestRunReporter_ZeroBudgetWaitsForCompletion 钉住「0 = 显式无预算」：
// 等钩子自然返回（与本原语引入前逐字一致），与 Timeout(0)「显式无超时」
// 口径同构。
func TestRunReporter_ZeroBudgetWaitsForCompletion(t *testing.T) {
	var done atomic.Bool
	completed, _ := chain.RunReporter(func() {
		time.Sleep(120 * time.Millisecond)
		done.Store(true)
	}, 0)
	if !completed {
		t.Fatal("budget=0 必须等钩子自然返回（显式无预算）")
	}
	if !done.Load() {
		t.Fatal("budget=0 时钩子必须在返回前跑完")
	}
}
