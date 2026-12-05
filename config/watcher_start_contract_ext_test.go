package config

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// programSource 是可编程的 ConfigSource：记录 Read/Watch 调用序、可注入
// 首读延迟与解析失败，用于钉住 Start 的订阅顺序、幂等与丢变更契约。
type programSource struct {
	mu         sync.Mutex
	data       []byte
	readErr    error
	reads      int
	watchCalls int
	order      []string
	onChange   func()
	readHook   func(readIdx int)
	watchCtx   context.Context
}

func newProgramSource(data []byte) *programSource {
	return &programSource{data: data}
}

func (s *programSource) Read() ([]byte, error) {
	s.mu.Lock()
	s.reads++
	idx := s.reads
	s.order = append(s.order, "read")
	data := append([]byte(nil), s.data...)
	err := s.readErr
	hook := s.readHook
	s.mu.Unlock()
	if hook != nil {
		hook(idx)
	}
	return data, err
}

// Watch 按 core#144 契约非阻塞：只登记回调并记录 ctx，立即返回。真实
// source（文件/Nacos）都会读 ctx.Done 来决定监听生命周期——nil ctx 在这里
// 会直接 panic，这正是 F11 ① 要用 OrBackground 拦下的形态。
func (s *programSource) Watch(ctx context.Context, onChange func()) {
	done := ctx.Done()
	s.mu.Lock()
	s.watchCalls++
	s.order = append(s.order, "watch")
	s.onChange = onChange
	s.watchCtx = ctx
	s.mu.Unlock()
	go func() { <-done }()
}

func (s *programSource) set(data []byte) {
	s.mu.Lock()
	s.data = data
	s.mu.Unlock()
}

func (s *programSource) fireChange() {
	s.mu.Lock()
	cb := s.onChange
	s.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (s *programSource) watchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.watchCalls
}

func (s *programSource) callOrder() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.order...)
}

func parseTestConfig(b []byte) (*testConfig, error) {
	c := &testConfig{}
	if err := Unmarshal(b, c); err != nil {
		return nil, err
	}
	return c, nil
}

// TestConfigWatcher_StartNilContext nil ctx = Background（core#159 全仓口径，
// 对齐 core#159 的 OrBackground 收敛）：Start(nil) 不得 nil 解引用 panic。
func TestConfigWatcher_StartNilContext(t *testing.T) {
	src := newProgramSource([]byte(`{"port":8080}`))
	w := NewConfigWatcher(src, parseTestConfig)
	if err := w.Start(nil); err != nil { //nolint:staticcheck // SA1012 故意传 nil，验证 core#159 口径
		t.Fatalf("Start(nil) err = %v, want nil", err)
	}
	if w.Get() == nil || w.Get().Port != 8080 {
		t.Fatalf("Start(nil) 后配置不可见：%+v", w.Get())
	}
}

// TestConfigWatcher_ReloadNilConfigRejected 解析器返回 (nil, nil) 必须按错误
// 处理（fail-closed）：nil 配置发布出去会让 Get() 的消费方 nil 解引用，
// 而 Start 还会报成功——配置来源坏了却被当成「空配置正常」。
func TestConfigWatcher_ReloadNilConfigRejected(t *testing.T) {
	src := newProgramSource([]byte(`{}`))
	w := NewConfigWatcher(src, func([]byte) (*testConfig, error) { return nil, nil })

	err := w.Reload()
	if err == nil {
		t.Fatal("parser 返回 (nil,nil) 必须拒载")
	}
	if !strings.Contains(err.Error(), "nil config") {
		t.Errorf("error should explain nil config rejection, got %v", err)
	}
	if w.Get() != nil {
		t.Errorf("nil 配置不得发布，Get() = %+v", w.Get())
	}
}

// TestConfigWatcher_StartNilConfigRejected Start 的首载同样拒载 (nil,nil)。
func TestConfigWatcher_StartNilConfigRejected(t *testing.T) {
	src := newProgramSource([]byte(`{}`))
	w := NewConfigWatcher(src, func([]byte) (*testConfig, error) { return nil, nil })
	if err := w.Start(context.Background()); err == nil {
		t.Fatal("Start 首载 parser 返回 (nil,nil) 必须报错")
	}
	if w.Get() != nil {
		t.Errorf("Start 失败不得发布 nil 配置，Get() = %+v", w.Get())
	}
}

// TestConfigWatcher_WatchNilConfigNotPublished 运行期热更同样 fail-closed：
// 一次坏的 (nil,nil) 解析不得把已发布的好配置替换成 nil。
func TestConfigWatcher_WatchNilConfigNotPublished(t *testing.T) {
	src := newProgramSource([]byte(`{"port":8080}`))
	var mu sync.Mutex
	calls := 0
	parser := func(b []byte) (*testConfig, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n > 1 {
			return nil, nil
		}
		return parseTestConfig(b)
	}
	w := NewConfigWatcher(src, parser)
	// 注入独立 logger：本用例故意触发重载失败日志，不能依赖进程级
	// slog.Default（同包其它用例会临时替换全局默认 logger 测 panic 收编，
	// 全局默认从恐慌 handler 恢复后标准库 log 重定向仍有残留）。
	capLog, capt := newCaptureLogger()
	w.SetLogger(capLog)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if w.Get() == nil || w.Get().Port != 8080 {
		t.Fatalf("首载配置不可见：%+v", w.Get())
	}

	src.fireChange()
	if got := w.Get(); got == nil || got.Port != 8080 {
		t.Fatalf("坏解析把已发布配置换成了 %+v（应保持旧快照）", got)
	}
	if msg := capt.lastMessage(); msg != "config reload failed" {
		t.Errorf("坏解析应记 ERROR 日志（可观测），last message = %q", msg)
	}
}

// TestConfigWatcher_StartIdempotent 重复 Start 不重复订阅：第二次 no-op 返回
// nil，ConfigSource.Watch 只被调用一次（双订阅会让同一变更触发两次重载）。
func TestConfigWatcher_StartIdempotent(t *testing.T) {
	src := newProgramSource([]byte(`{"port":8080}`))
	w := NewConfigWatcher(src, parseTestConfig)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("second Start should be a no-op nil, got %v", err)
	}
	if got := src.watchCount(); got != 1 {
		t.Errorf("Watch called %d times, want 1（重复 Start 不得重复订阅）", got)
	}
}

// TestConfigWatcher_StartIdempotentReturnsExistingError 首启失败后重复 Start
// 返回**既有错误**且不重新订阅（重新订阅会把 Watch 挂两次，而失败原因仍在）。
func TestConfigWatcher_StartIdempotentReturnsExistingError(t *testing.T) {
	src := newProgramSource([]byte(`{}`))
	src.readErr = errors.New("source unavailable")
	w := NewConfigWatcher(src, parseTestConfig)

	first := w.Start(context.Background())
	if first == nil {
		t.Fatal("首次 Start 应返回 Read 错误")
	}
	second := w.Start(context.Background())
	if second == nil || second.Error() != first.Error() {
		t.Fatalf("重复 Start = %v, want 既有错误 %v", second, first)
	}
	if got := src.watchCount(); got != 1 {
		t.Errorf("Watch called %d times, want 1（失败也不得重复订阅）", got)
	}
}

// TestConfigWatcher_StartSubscribesBeforeInitialRead 钉住 F11 的订阅顺序：
// 先 Watch 再首读，「Subscribe → Read」之间到达的变更由 Watch 回调兜住，
// 不会出现「读快照时源已变、但订阅还没建立」的丢变更窗口。
func TestConfigWatcher_StartSubscribesBeforeInitialRead(t *testing.T) {
	src := newProgramSource([]byte(`{"port":8080}`))
	w := NewConfigWatcher(src, parseTestConfig)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	order := src.callOrder()
	if len(order) < 2 || order[0] != "watch" || order[1] != "read" {
		t.Fatalf("调用序 = %v, want [watch read ...]（先订阅后读）", order)
	}
}

// TestConfigWatcher_StartDoesNotLoseChangeDuringInitialRead 关键交错：订阅
// 建立后、首读返回前源发生变更，Watch 回调先被触发。旧「先读后订阅」会
// 丢这次变更；「订阅后读」若不做首载门控，回调读到的新值还可能被首读的
// 旧快照按 readSeq 反盖回去。实现必须让回调等首载完成后再读——最终
// Get() 是新值。
func TestConfigWatcher_StartDoesNotLoseChangeDuringInitialRead(t *testing.T) {
	src := newProgramSource([]byte(`{"port":1}`))
	src.readHook = func(readIdx int) {
		if readIdx != 1 {
			return
		}
		// 首读已经拷贝了旧快照，此时源变更并触发 Watch 回调（回调必须
		// 等首载完成，不能先读后写把旧值盖回来）。回调走独立 goroutine，
		// 不能在 Read 调用栈上同步执行（否则阻塞等 ready 会自锁）。
		src.set([]byte(`{"port":2}`))
		go src.fireChange()
		// 给回调足够时间抵达首载门控点。
		time.Sleep(20 * time.Millisecond)
	}
	w := NewConfigWatcher(src, parseTestConfig)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cfg := w.Get(); cfg != nil && cfg.Port == 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("首读期间到达的变更丢失：Get() = %+v, want port=2", w.Get())
}
