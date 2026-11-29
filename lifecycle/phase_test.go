package lifecycle

// 阶段感知注册（core#265）的行为钉子：跨阶段执行序、PhaseClose 逆序、
// 关停进行中晚注册的收敛补齐（core#116 口径的阶段化推广）、第二枪 abort
// 覆盖所有阶段的剩余任务（core#142）。
import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// recorder 线性记录事件序（关停序列单 goroutine 执行，普通切片即可）。
type phaseRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *phaseRecorder) record(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *phaseRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	copy(out, r.events)
	return out
}

func assertOrder(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("事件序 = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("事件序 = %v, want %v", got, want)
		}
	}
}

// TestManager_AddInPhase_PhaseOrdering 钉住跨阶段执行序：Phase 数值序分窗
// （Default → PreClose → Close → Wait → Final），同阶段内按注册序，唯
// PhaseClose 逆序（后注册的资源先释放）。纯 Add 用户（全部 PhaseDefault）
// 不受影响：同窗 FIFO = 注册序。
func TestManager_AddInPhase_PhaseOrdering(t *testing.T) {
	m := New(5 * time.Second)
	rec := &phaseRecorder{}
	mk := func(name string) func(context.Context) error {
		return func(context.Context) error { rec.record(name); return nil }
	}

	// 注册序刻意打乱，执行序必须只由 (阶段, 注册序) 决定。
	m.Add("plain-1", mk("plain-1"), 0)                    // Default（先于一切阶段）
	m.AddInPhase(PhaseFinal, "final-a", mk("final-a"), 0) // Final
	m.Add("plain-2", mk("plain-2"), 0)                    // Default（与 plain-1 保序）
	m.AddInPhase(PhaseClose, "res-1", mk("res-1"), 0)     // Close（逆序：后注册先跑）
	m.AddInPhase(PhaseWait, "wait-a", mk("wait-a"), 0)    // Wait
	m.AddInPhase(PhasePreClose, "hook-1", mk("hook-1"), 0)
	m.AddInPhase(PhaseClose, "res-2", mk("res-2"), 0)
	m.AddInPhase(PhaseFinal, "final-b", mk("final-b"), 0)
	m.AddInPhase(PhasePreClose, "hook-2", mk("hook-2"), 0)

	m.Shutdown(context.Background())
	assertOrder(t, rec.snapshot(), []string{
		"plain-1", "plain-2", // Default：注册序
		"hook-1", "hook-2", // PreClose：注册序
		"res-2", "res-1", // Close：注册逆序
		"wait-a",             // Wait
		"final-a", "final-b", // Final：注册序
	})
}

// TestManager_Shutdown_PicksUpLatePhaseCloseAdd 钉住阶段化的收敛语义
// （core#116 口径推广）：PhaseClose 执行期内经 AddInPhase 新注册的资源
// closer 仍在本窗内按逆序补跑——晚注册者位次最新，紧随当前任务执行。
func TestManager_Shutdown_PicksUpLatePhaseCloseAdd(t *testing.T) {
	m := New(5 * time.Second)
	rec := &phaseRecorder{}
	mk := func(name string) func(context.Context) error {
		return func(context.Context) error { rec.record(name); return nil }
	}

	m.AddInPhase(PhasePreClose, "hook", mk("hook"), 0)
	m.AddInPhase(PhaseClose, "res-1", mk("res-1"), 0)
	m.AddInPhase(PhaseClose, "res-2", func(_ context.Context) error {
		rec.record("res-2")
		// 模拟 nacos 延迟注册：closer 执行期内才拿到反注册句柄
		m.AddInPhase(PhaseClose, "late-res", mk("late-res"), 0)
		return nil
	}, 0)
	m.AddInPhase(PhaseWait, "wait", mk("wait"), 0)

	m.Shutdown(context.Background())
	assertOrder(t, rec.snapshot(), []string{
		"hook",
		"res-2",
		"late-res", // 晚注册 = 逆序位次最新 → 紧随当前任务
		"res-1",
		"wait",
	})
}

// TestManager_Shutdown_LateDefaultAddDuringPhaseCloseNeverMissed 钉住
// 「已过阶段的晚注册不被静默漏调」：PhaseClose 执行期内经 Add（落
// PhaseDefault，该阶段已过）登记的任务按「尽早补跑」执行——排在当前任务
// 之后、剩余任务之前，成功/失败与普通任务同口径可观测。这是 AddInPhase
// godoc 承诺的一半（另一半——同阶段补位——由上一个用例钉住）。
func TestManager_Shutdown_LateDefaultAddDuringPhaseCloseNeverMissed(t *testing.T) {
	m := New(5 * time.Second)
	rec := &phaseRecorder{}
	mk := func(name string) func(context.Context) error {
		return func(context.Context) error { rec.record(name); return nil }
	}

	m.AddInPhase(PhaseClose, "res-1", func(_ context.Context) error {
		rec.record("res-1")
		m.Add("late-default", mk("late-default"), 0) // Default 阶段已过
		return nil
	}, 0)
	m.AddInPhase(PhaseClose, "res-2", mk("res-2"), 0)
	m.AddInPhase(PhaseWait, "wait", mk("wait"), 0)

	m.Shutdown(context.Background())
	assertOrder(t, rec.snapshot(), []string{
		"res-2",
		"res-1",
		"late-default", // 已过阶段：尽早补跑，不静默漏调（core#116）
		"wait",
	})
	if errs := m.Errors(); len(errs) != 0 {
		t.Errorf("补跑任务成功时 Errors() 应为空, got %v", errs)
	}
}

// TestManager_AddInPhase_TimeoutSemantics 钉住 AddInPhase 的预算语义与
// Add 逐字一致：0 用 Manager 默认预算；负数不设预算（core#86 口径）。
func TestManager_AddInPhase_TimeoutSemantics(t *testing.T) {
	m := New(80 * time.Millisecond)

	// timeout=0 → 默认预算 80ms：closer 拿到的 ctx 80ms 后到期
	zeroRan := make(chan error, 1)
	m.AddInPhase(PhaseClose, "zero", func(ctx context.Context) error {
		<-ctx.Done()
		zeroRan <- ctx.Err()
		return ctx.Err()
	}, 0)
	// timeout<0 → 无预算：ctx 永不到期（closer 主动返回）
	negDone := make(chan struct{})
	m.AddInPhase(PhaseClose, "neg", func(ctx context.Context) error {
		if ctx.Err() == nil {
			close(negDone)
		}
		return nil
	}, -1)

	done := make(chan struct{})
	go func() {
		m.Shutdown(context.Background())
		close(done)
	}()
	select {
	case err := <-zeroRan:
		if err != context.DeadlineExceeded {
			t.Fatalf("timeout=0 应使用 Manager 默认预算 80ms, got ctx err %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout=0 的任务未受默认预算约束（core#86 回归）")
	}
	select {
	case <-negDone:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timeout<0 的任务不应带预算（ctx 提前到期）")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown 挂死")
	}
}

// TestListenLoop_SecondSignalAbortsAcrossPhases 钉住第二枪 abort 的阶段化
// 覆盖面（core#142）：资源关闭执行期收到第二枪后，**所有阶段**的剩余任务
// 全部跳过并逐个记入 Errors()——不存在「某阶段的任务逃过跳过」的缝隙。
func TestListenLoop_SecondSignalAbortsAcrossPhases(t *testing.T) {
	m := New(time.Second)
	m.SetDrainTimeout(50 * time.Millisecond)

	entered := make(chan struct{})
	var enteredOnce sync.Once
	var slowRan atomic.Bool
	var waitRan, finalRan atomic.Bool
	m.AddInPhase(PhaseClose, "slow", func(ctx context.Context) error {
		enteredOnce.Do(func() { close(entered) })
		slowRan.Store(true)
		<-ctx.Done()
		return ctx.Err()
	}, 2*time.Second)
	m.AddInPhase(PhaseWait, "wait-job", func(context.Context) error {
		waitRan.Store(true)
		return nil
	}, 0)
	m.AddInPhase(PhaseFinal, "final-job", func(context.Context) error {
		finalRan.Store(true)
		return nil
	}, 0)

	sig := make(chan os.Signal, 2)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		m.listenLoop(sig)
	}()

	sig <- syscall.SIGTERM
	waitUntil(t, 2*time.Second, "slow closer 应已开始执行", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})

	sig <- syscall.SIGTERM // 关闭执行期第二枪
	select {
	case <-loopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("第二枪未生效：关停未收敛")
	}

	if waitRan.Load() || finalRan.Load() {
		t.Fatal("第二枪后 Wait/Final 阶段的剩余任务不得再执行")
	}
	found := 0
	for _, err := range m.Errors() {
		if strings.Contains(err.Error(), "skipped, shutdown aborted by signal") {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("Wait/Final 剩余任务应逐个记入 Errors()（skipped ×2）, got %d: %v", found, m.Errors())
	}
	if !slowRan.Load() {
		t.Fatal("正在执行的 closer 应已执行（第二枪只取消，不抹已开始的任务）")
	}
}
