package config

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// watchCtxSource 记录每次 Watch 收到的订阅 ctx，用于断言 Close 后不存在
// 「仍活着的新订阅」。
type watchCtxSource struct {
	mu   sync.Mutex
	ctxs []context.Context
}

func (s *watchCtxSource) Read() ([]byte, error) {
	return []byte(`{"port":1}`), nil
}

func (s *watchCtxSource) Watch(ctx context.Context, _ func()) {
	s.mu.Lock()
	s.ctxs = append(s.ctxs, ctx)
	s.mu.Unlock()
}

func (s *watchCtxSource) watchCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ctxs)
}

func (s *watchCtxSource) allCanceled() bool {
	s.mu.Lock()
	ctxs := append([]context.Context(nil), s.ctxs...)
	s.mu.Unlock()
	for _, ctx := range ctxs {
		select {
		case <-ctx.Done():
		default:
			return false
		}
	}
	return true
}

// TestConfigWatcher_StartAfterCloseRejected 已关闭的 watcher 拒绝 Start：
// 不得再建立源订阅（旧实现在 Close 后仍会调用 ConfigSource.Watch，只是
// 随后的 Reload 报 closed，订阅已经挂在一个已关闭的 watcher 上）。
func TestConfigWatcher_StartAfterCloseRejected(t *testing.T) {
	src := &watchCtxSource{}
	w := NewConfigWatcher[testConfig](src, parseTestConfig)

	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err := w.Start(context.Background())
	if err == nil {
		t.Fatal("Close 后 Start 必须返回错误")
	}
	if !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Start 错误应说明 closed，实得 %v", err)
	}
	if got := src.watchCalls(); got != 0 {
		t.Fatalf("Close 后 Start 不应建立源订阅，Watch 被调用 %d 次", got)
	}
	if w.Get() != nil {
		t.Fatalf("Close 后 Start 不应发布配置，Get = %+v", w.Get())
	}
}

// TestConfigWatcher_CloseSerializesWithReload 阻塞在解析中的 Reload 与 Close
// 竞态：Close 返回后不得再发生 Swap。旧实现只在 Reload 入口查 closed（已
// 通过）且在入队时丢弃回调，但 Swap 仍发生在 Close 返回之后——消费方在
// 关停后看到被换掉的新配置。
func TestConfigWatcher_CloseSerializesWithReload(t *testing.T) {
	src := &blockingSource{data: []byte(`{"name":"v0"}`)}
	parseEntered := make(chan struct{})
	release := make(chan struct{})
	parser := func(d []byte) (*testConfig, error) {
		var cfg testConfig
		if err := json.Unmarshal(d, &cfg); err != nil {
			return nil, err
		}
		if cfg.Name == "v1" {
			close(parseEntered)
			<-release
		}
		return &cfg, nil
	}
	w := NewConfigWatcher[testConfig](src, parser)
	if err := w.Reload(); err != nil { // 初始 v0
		t.Fatalf("initial Reload: %v", err)
	}

	src.set([]byte(`{"name":"v1"}`))
	done := make(chan error, 1)
	go func() { done <- w.Reload() }()
	select {
	case <-parseEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Reload 未进入解析阶段")
	}

	// Reload 停在「Read 完成、尚未 Swap」的窗口内：Close 返回后放行它。
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Close 期间放行的 Reload err = %v, want closed 错误", err)
	}
	if got := w.Get(); got == nil || got.Name != "v0" {
		t.Fatalf("Close 返回后不得再 Swap：Get = %+v, want v0", got)
	}
}

// TestConfigWatcher_ConcurrentStartAndClose 并发 Start/Close（-race）：
// 无论调度次序如何，Close 返回后任何已建立的订阅 ctx 都必须已取消，
// 且不能有 cancelWatch 字段的数据竞争。
func TestConfigWatcher_ConcurrentStartAndClose(t *testing.T) {
	for range 64 {
		src := &watchCtxSource{}
		w := NewConfigWatcher[testConfig](src, parseTestConfig)

		gate := make(chan struct{})
		startDone := make(chan error, 1)
		closeDone := make(chan error, 1)
		go func() {
			<-gate
			startDone <- w.Start(context.Background())
		}()
		go func() {
			<-gate
			closeDone <- w.Close(context.Background())
		}()
		close(gate)

		select {
		case <-startDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Start 未在预算内返回")
		}
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close 未在预算内返回")
		}
		if !src.allCanceled() {
			t.Fatalf("Close 返回后仍有未取消的源订阅（Watch 次数=%d）", src.watchCalls())
		}
	}
}

// TestConfigWatcher_SetMaxPendingConcurrentWithCoalesce（-race）：
// SetMaxPending 并发写 maxPending 与 Reload 在锁外记日志读 maxPending 曾构成
// 数据竞争；回调阻塞让队列持续触发合并路径，放大竞争窗口。
func TestConfigWatcher_SetMaxPendingConcurrentWithCoalesce(t *testing.T) {
	src := &countingSource{content: "v0"}
	w := NewConfigWatcher[string](src, func(b []byte) (*string, error) {
		s := string(b)
		return &s, nil
	})
	w.SetMaxPending(1)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()
	w.OnChange(func(old, new *string) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})

	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	src.set("v1")
	src.fire()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("首个回调未进入（队列无法开始堆积）")
	}

	stop := make(chan struct{})
	setterDone := make(chan struct{})
	go func() {
		defer close(setterDone)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			w.SetMaxPending(1 + i%4)
		}
	}()

	for i := 2; i < 300; i++ {
		src.set(fmt.Sprintf("v%d", i))
		if err := w.Reload(); err != nil {
			t.Fatalf("Reload %d: %v", i, err)
		}
	}
	close(stop)
	<-setterDone
	releaseFn()
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
