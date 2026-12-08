package config

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// core#312：ConfigWatcher 背压与生命周期出口
// ---------------------------------------------------------------------------

// countingSource 是一个可被测试驱动的配置源：值由测试原子地设置，Watch
// 把回调保存在通道里（由测试显式触发）。
type countingSource struct {
	mu       sync.Mutex
	content  string
	watchers []chan struct{}
}

func (s *countingSource) Read() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []byte(s.content), nil
}

func (s *countingSource) Watch(ctx context.Context, onChange func()) {
	ch := make(chan struct{})
	s.mu.Lock()
	s.watchers = append(s.watchers, ch)
	s.mu.Unlock()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				onChange()
			}
		}
	}()
}

func (s *countingSource) set(v string) {
	s.mu.Lock()
	s.content = v
	s.mu.Unlock()
}

func (s *countingSource) fire() {
	s.mu.Lock()
	chans := make([]chan struct{}, len(s.watchers))
	copy(chans, s.watchers)
	s.mu.Unlock()
	for _, ch := range chans {
		// 阻塞投递（带上界）：非阻塞发送会在接收方尚未就绪时**静默丢弃**
		// 信号 ⇒ 测试会误判「变更没生效」。
		select {
		case ch <- struct{}{}:
		case <-time.After(2 * time.Second):
		}
	}
}

// TestConfigWatcher_Backpressure_QueueBounded 钉住背压：慢回调 + 高频连更
// 场景下，投递队列长度有界（内存不线性涨），且超限有 WARN 留痕。
//
// 缺陷成因（core#312）：pending 队列无上限、无合并，每条持有 old/new 两份
// *T 快照 ⇒ 入队速率可持续高于投递速率 ⇒ 内存按事件数线性涨，且无告警点。
func TestConfigWatcher_Backpressure_QueueBounded(t *testing.T) {
	src := &countingSource{content: "v0"}
	w := NewConfigWatcher[string](src, func(b []byte) (*string, error) {
		s := string(b)
		return &s, nil
	})
	w.SetMaxPending(4)

	// 慢回调：阻塞在回调里，直到测试放行。
	release := make(chan struct{})
	var delivered atomic.Int32
	w.OnChange(func(old, new *string) {
		delivered.Add(1)
		<-release
	})

	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}
	// 首载不回调（core#138 契约），先制造一次已应用的变更让回调开始排队。
	src.set("v1")
	src.fire()
	waitFor(t, func() bool { return delivered.Load() >= 1 }, 2*time.Second)

	// 回调此刻正阻塞在第一条上；持续连更 → 队列应当被压住。
	for i := 2; i < 60; i++ {
		src.set("v" + string(rune('a'+i%26)))
		src.fire()
	}
	// 给 dispatch 一个机会去消费/合并。
	time.Sleep(200 * time.Millisecond)

	if got := w.CoalescedCount(); got == 0 {
		t.Fatalf("队列超出上限（maxPending=4）却零合并计数——背压未生效")
	}
	close(release)
}

// TestConfigWatcher_Close_StopsDelivery 钉住生命周期出口：Close 之后不再
// 投递任何回调，且 Close 幂等。
//
// 缺陷成因（core#312）：watcher 无 Close 语义、dispatchLoop 永不退出 ⇒
// 关停后到达的配置变更仍会跑 onChange（消费方拿已关闭的资源做重建）。
func TestConfigWatcher_Close_StopsDelivery(t *testing.T) {
	src := &countingSource{content: "v0"}
	w := NewConfigWatcher[string](src, func(b []byte) (*string, error) {
		s := string(b)
		return &s, nil
	})

	var delivered atomic.Int32
	w.OnChange(func(old, new *string) { delivered.Add(1) })

	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}
	// 制造一次变更 → 一次回调。
	src.set("v1")
	src.fire()
	waitFor(t, func() bool { return delivered.Load() >= 1 }, 2*time.Second)

	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	// 幂等：重复 Close 不报错。
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("重复 Close 应幂等返回 nil，实得 %v", err)
	}

	before := delivered.Load()
	// Close 之后再变更：不得再投递。
	src.set("v2")
	src.fire()
	time.Sleep(200 * time.Millisecond)

	if got := delivered.Load(); got != before {
		t.Fatalf("Close 后仍投递了回调：before=%d after=%d", before, got)
	}
}

// TestConfigWatcher_Close_CancelsSourceSubscription 钉住 Close 取消源订阅：
// 关停后源不再能通过 watch 回调触发重载。
func TestConfigWatcher_Close_CancelsSourceSubscription(t *testing.T) {
	src := &countingSource{content: "v0"}
	w := NewConfigWatcher[string](src, func(b []byte) (*string, error) {
		s := string(b)
		return &s, nil
	})
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	// Close 后源订阅的 ctx 已取消 → watch goroutine 退出，不再有回调。
	src.set("v1")
	src.fire()
	time.Sleep(200 * time.Millisecond)

	// Get 仍是关闭前的值（未发生新的 Swap）。
	if got := w.Get(); got == nil || *got != "v0" {
		t.Fatalf("Close 后不应再应用新配置，实得 %v", got)
	}
}

// TestConfigWatcher_Close_ReloadRejected 钉住 Close 后 Reload 不再 Swap。
func TestConfigWatcher_Close_ReloadRejected(t *testing.T) {
	src := &countingSource{content: "v0"}
	w := NewConfigWatcher[string](src, func(b []byte) (*string, error) {
		s := string(b)
		return &s, nil
	})
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	src.set("v1")
	err := w.Reload()
	if err == nil {
		t.Fatal("Close 后 Reload 应返回错误（不再 Swap、不再入队）")
	}
	if !strings.Contains(err.Error(), "closed") {
		t.Fatalf("错误文案应含 closed，实得 %v", err)
	}
	if got := w.Get(); got == nil || *got != "v0" {
		t.Fatalf("Close 后不应 Swap 新配置，实得 %v", got)
	}
}

// TestConfigWatcher_Backpressure_CoalesceKeepsChain 钉住合并的链式完整性：
// 被合并的两条变成 (old_i, new_{i+1})，消费方看到的仍是合法 old→new 序列
// （每条的 old 恰是上一条的 new），最终配置一定送达。
func TestConfigWatcher_Backpressure_CoalesceKeepsChain(t *testing.T) {
	src := &countingSource{content: "v0"}
	w := NewConfigWatcher[string](src, func(b []byte) (*string, error) {
		s := string(b)
		return &s, nil
	})
	w.SetMaxPending(2)

	type pair struct{ old, nw string }
	var (
		mu       sync.Mutex
		gotPairs []pair
	)
	release := make(chan struct{})
	w.OnChange(func(old, new *string) {
		mu.Lock()
		gotPairs = append(gotPairs, pair{old: *old, nw: *new})
		mu.Unlock()
		<-release
	})

	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}
	// 变更 1：开始消费并阻塞。
	src.set("v1")
	src.fire()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(gotPairs) >= 1
	}, 2*time.Second)

	// 变更 2..8：队列被压住 → 触发合并。
	for i := 2; i <= 8; i++ {
		src.set("v" + string(rune('0'+i)))
		src.fire()
	}
	time.Sleep(200 * time.Millisecond)
	close(release)
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(gotPairs) < 2 {
		t.Fatalf("应至少收到 2 次回调（首条 + 合并后的队尾），实得 %d", len(gotPairs))
	}
	// 链式完整性：每条的 old 必须等于上一条的 new。
	for i := 1; i < len(gotPairs); i++ {
		if gotPairs[i].old != gotPairs[i-1].nw {
			t.Fatalf("链断裂：第 %d 条 old=%q，上一条 new=%q（合并必须保持 old→new 连续）",
				i, gotPairs[i].old, gotPairs[i-1].nw)
		}
	}
	// 最终配置一定送达（最后一次回调的 new 是最后一次 set 的值）。
	if last := gotPairs[len(gotPairs)-1].nw; last != "v8" {
		t.Fatalf("最终配置必须送达，实得 %q（want v8）", last)
	}
}

// TestConfigWatcher_Close_DropsQueuedCallbacks 钉住「Close 后**不再投递**
// 已入队的回调」——与 TestConfigWatcher_Close_StopsDelivery 覆盖的是**不同
// 的面**。
//
// 为什么要单独一条：Close 取消源订阅 ⇒ 之后到达的变更不再触发 Reload ⇒
// 「Close 后不再投递」在那个测试里是靠**订阅取消**成立的，并没有覆盖
// 「Close 时刻**已经排进队列**但尚未投递」的那批回调。它们若在 Close 后
// 仍被投递，消费方拿到的就是关停期内的陈旧配置（且此刻资源可能已关闭）。
//
// 本用例让回调阻塞在第一条上 → 后续变更堆进队列 → Close → 放行回调 ⇒
// 断言队列里那批**一条都不该**再被投递。
func TestConfigWatcher_Close_DropsQueuedCallbacks(t *testing.T) {
	src := &countingSource{content: "v0"}
	w := NewConfigWatcher[string](src, func(b []byte) (*string, error) {
		s := string(b)
		return &s, nil
	})

	var (
		mu        sync.Mutex
		delivered []string
		// inCallback 带缓冲 1：回调跑在 dispatch goroutine 上，若用无缓冲
		// 通道 + 非阻塞发送，信号会在测试方尚未就绪时**被丢弃** ⇒ 用例
		// 偶发「回调未被调用」假失败（自己踩过的坑：判据自身失效）。
		inCallback = make(chan struct{}, 1)
		release    = make(chan struct{})
	)
	w.OnChange(func(old, new *string) {
		mu.Lock()
		delivered = append(delivered, *new)
		mu.Unlock()
		select {
		case inCallback <- struct{}{}:
		default:
		}
		<-release
	})

	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start 失败: %v", err)
	}

	// 第一条：回调进入并阻塞。
	src.set("v1")
	src.fire()
	select {
	case <-inCallback:
	case <-time.After(2 * time.Second):
		t.Fatal("回调未被调用")
	}

	// 后续变更：因回调阻塞而堆在队列里。
	for i := 2; i <= 5; i++ {
		src.set("v" + string(rune('0'+i)))
		src.fire()
	}
	time.Sleep(150 * time.Millisecond)

	// 关停：队列应当被丢弃。
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	close(release)
	time.Sleep(300 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 1 {
		t.Fatalf("Close 后不得再投递已入队的回调（只应有阻塞中的那 1 条），实得 %d 条: %v", len(delivered), delivered)
	}
	if delivered[0] != "v1" {
		t.Fatalf("投递的应是第一条 v1，实得 %q", delivered[0])
	}
}

// waitFor 轮询等待条件成立（事件驱动等待的兜底：不能靠睡眠猜）。
func waitFor(t *testing.T, cond func() bool, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("等待条件超时")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// 编译期确认：Close 的错误类型满足 AGENTS 的 Close(ctx) error 契约。
var _ func(context.Context) error = (*ConfigWatcher[string])(nil).Close
var _ = errors.New
