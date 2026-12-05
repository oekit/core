package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// errLogSinkBoom 是宿主日志出口 panic 的探针哨兵：关停流程必须把 logger
// panic 收编为 Errors() 里的合成错误，且 panic 值身份不丢（errors.Is 可判）。
var errLogSinkBoom = errors.New("log sink boom")

// panickingLogHandler 是「宿主 slog.Handler 内部 panic」的确定性注入点：
// Enabled 正常放行、Handle 一律 panic——这正是审计实测的现场（第三方日志
// SDK 内部错误 / 并发 map 写 / 序列化故障）。关停主路径上的首个 Info 就会
// 炸掉整个流程。
type panickingLogHandler struct{ panicValue any }

func (h panickingLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h panickingLogHandler) Handle(context.Context, slog.Record) error {
	panic(h.panicValue)
}

func (h panickingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h panickingLogHandler) WithGroup(string) slog.Handler      { return h }

func panickingLogger(v any) *slog.Logger {
	return slog.New(panickingLogHandler{panicValue: v})
}

// assertLogPanicRecorded 断言 Errors() 至少有一条点名「log sink panicked」
// 且包装了注入的 panic 值（identity 经 pkg/errors.Recovered 保留）。
func assertLogPanicRecorded(t *testing.T, mgr *Manager) {
	t.Helper()
	errs := mgr.Errors()
	if len(errs) == 0 {
		t.Fatal("logger panic 未进入 Errors()——关停异常被静默吞掉")
	}
	var found bool
	for _, err := range errs {
		if strings.Contains(err.Error(), "log sink panicked") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Errors() 中没有「log sink panicked」合成错误：%v", errs)
	}
	var identity bool
	for _, err := range errs {
		if errors.Is(err, errLogSinkBoom) {
			identity = true
			break
		}
	}
	if !identity {
		t.Errorf("logger panic 值身份丢失（errors.Is(errLogSinkBoom) 全 false）：%v", errs)
	}
}

// TestShutdown_SurvivesPanickingLogger 回归审计 F2：宿主 slog.Handler panic
// 时，公开 Shutdown 路径必须继续关停全部 closer/teardown（历史行为：首个
// Info 炸掉关停流程，0 个 closer 执行、Errors() 空、sync.Once 已消费不可重试）。
func TestShutdown_SurvivesPanickingLogger(t *testing.T) {
	mgr := New(time.Second, WithLogger(panickingLogger(errLogSinkBoom)))

	var teardowns, closers int
	mgr.AddTeardown(func() { teardowns++ })
	mgr.Add("first", func(context.Context) error { closers++; return nil }, 0)
	mgr.Add("second", func(context.Context) error { closers++; return nil }, 0)

	mgr.Shutdown(context.Background())

	if teardowns != 1 {
		t.Errorf("teardown 执行 %d 次, want 1（logger panic 不得中断关停）", teardowns)
	}
	if closers != 2 {
		t.Errorf("closer 执行 %d 个, want 2（logger panic 不得中断关停）", closers)
	}
	if !mgr.shutdownDone.Load() {
		t.Error("关停未走到完成态")
	}
	assertLogPanicRecorded(t, mgr)
}

// TestListen_SurvivesPanickingLogger 回归审计 F2 的信号路径：logger panic
// 不得阻断「停收新请求 → 排空 → 关资源」，Acquire 在 Listen 返回后必须已
// 被停止接受（stopAccepting 仍发生）。
func TestListen_SurvivesPanickingLogger(t *testing.T) {
	mgr := New(time.Second, WithLogger(panickingLogger(errLogSinkBoom)))

	var teardowns, closers int
	mgr.AddTeardown(func() { teardowns++ })
	mgr.Add("closer", func(context.Context) error { closers++; return nil }, 0)

	ch := make(chan os.Signal, 1)
	ch <- syscall.SIGTERM
	mgr.listenLoop(ch)

	if teardowns != 1 || closers != 1 {
		t.Errorf("teardown=%d closer=%d, want 1/1（信号关停路径必须继续执行资源关闭）", teardowns, closers)
	}
	if mgr.Acquire() {
		t.Error("Listen 返回后仍接受新请求——stopAccepting 未发生")
	}
	if !mgr.shutdownDone.Load() {
		t.Error("信号路径未走到关停完成态")
	}
	assertLogPanicRecorded(t, mgr)
}

// TestShutdown_PanickingLoggerWithFailedCloser logger panic 不得掩盖真实的
// closer 失败：两类错误都要在 Errors() 里（关停报告不能只留日志故障）。
func TestShutdown_PanickingLoggerWithFailedCloser(t *testing.T) {
	closerErr := errors.New("closer failed")
	mgr := New(time.Second, WithLogger(panickingLogger(errLogSinkBoom)))
	mgr.Add("fails", func(context.Context) error { return closerErr }, 0)

	mgr.Shutdown(context.Background())

	var sawCloser bool
	for _, err := range mgr.Errors() {
		if errors.Is(err, closerErr) {
			sawCloser = true
		}
	}
	if !sawCloser {
		t.Errorf("closer 失败未进入 Errors()：%v", mgr.Errors())
	}
}
