package lifecycle

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestReadyProbe_SlowDialBoundedByTotalTimeout 慢拨号（总预算 < 单次 DialTimeout）
// 必须被总 deadline 截断：DialContext 收到带 deadline 的 ctx，Run 在预算附近
// 返回超时错误且不回调 OnReady（core#deep-1223）。
func TestReadyProbe_SlowDialBoundedByTotalTimeout(t *testing.T) {
	const budget = 80 * time.Millisecond
	p := NewReadyProbe(
		WithProbeTimeout(budget),
		WithDialTimeout(10*time.Second),
		WithRetryInterval(time.Minute),
	)

	var observedDeadline time.Time
	p.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dl, ok := ctx.Deadline(); ok {
			observedDeadline = dl
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	readyCalled := false

	start := time.Now()
	err := p.Run(context.Background(), ProbeRequest{
		Target:  staticTarget("tcp", "10.0.0.1:9", nil),
		OnReady: func(context.Context) { readyCalled = true },
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("慢拨号越过总预算后 Run err = nil, want 超时错误")
	}
	if errors.Is(err, ErrProbeAborted) {
		t.Errorf("预算超时被误标为 ErrProbeAborted: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("超时错误链应保留拨号被 deadline 截断的根因: %v", err)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("错误应说明 timeout: %v", err)
	}
	if readyCalled {
		t.Error("总预算耗尽不得回调 OnReady")
	}
	if elapsed > time.Second {
		t.Errorf("慢拨号未被总超时约束: elapsed=%s（预算 %s）", elapsed, budget)
	}
	if observedDeadline.IsZero() {
		t.Fatal("DialContext 未收到带 deadline 的 ctx")
	}
	if observedDeadline.After(start.Add(500 * time.Millisecond)) {
		t.Errorf("DialContext 的 deadline 未对齐探活总预算: %v（start=%v）", observedDeadline, start)
	}
}

// TestReadyProbe_SuccessPathAfterDeadline 拨号在 deadline 之后才成功：即使
// 连接可用，成功路径也必须复核总预算——不得再回调 OnReady（core#deep-1223）。
func TestReadyProbe_SuccessPathAfterDeadline(t *testing.T) {
	p := NewReadyProbe(
		WithProbeTimeout(40*time.Millisecond),
		WithDialTimeout(5*time.Second),
	)
	p.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		<-ctx.Done()
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	readyCalled := false

	start := time.Now()
	err := p.Run(context.Background(), ProbeRequest{
		Target:  staticTarget("tcp", "127.0.0.1:9", nil),
		OnReady: func(context.Context) { readyCalled = true },
	})
	elapsed := time.Since(start)

	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("deadline 后成功拨号 Run err = %v, want timeout 错误", err)
	}
	if readyCalled {
		t.Error("越过总预算的成功路径不得回调 OnReady")
	}
	if elapsed > time.Second {
		t.Errorf("成功路径未受总超时约束: elapsed=%s", elapsed)
	}
}

// TestReadyProbe_RetryWaitBoundedByTotalTimeout 重试间隔远大于总预算时，
// 等待阶段也必须被 deadline 截断并保留最后一次 dial 错误（core#deep-1223）。
func TestReadyProbe_RetryWaitBoundedByTotalTimeout(t *testing.T) {
	dialErr := errors.New("dial failed (test seam)")
	p := NewReadyProbe(
		WithProbeTimeout(60*time.Millisecond),
		WithRetryInterval(10*time.Second),
	)
	p.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, dialErr
	}
	readyCalled := false

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- p.Run(context.Background(), ProbeRequest{
			Target:  staticTarget("tcp", "127.0.0.1:9", nil),
			OnReady: func(context.Context) { readyCalled = true },
		})
	}()

	select {
	case err := <-done:
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("Run err = nil, want 超时错误")
		}
		if errors.Is(err, ErrProbeAborted) {
			t.Errorf("超时错误被误标为 ErrProbeAborted: %v", err)
		}
		if !strings.Contains(err.Error(), "timeout") {
			t.Errorf("错误应说明 timeout: %v", err)
		}
		if !errors.Is(err, dialErr) {
			t.Errorf("超时错误链丢失最后一次 dial 错误（%%w）: %v", err)
		}
		if readyCalled {
			t.Error("超时不得回调 OnReady")
		}
		if elapsed > 2*time.Second {
			t.Errorf("重试等待未被总超时约束: elapsed=%s（预算 60ms）", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("探活总超时未约束重试等待（retry=10s 阻塞超过预算）")
	}
}

// TestReadyProbe_DeadlineCutFirstDialIsNotLastDialErr 回归 core#371：
// 首拨被 probeCtx 的 deadline 截断（dial 返回的是 deadline 造成的 i/o timeout，
// 不是真实连接失败）时，它不得被记成「最后一次真实 dial 错误」——超时错误链
// 应退回 context.DeadlineExceeded，不能把 i/o timeout 伪装成 dial 根因。
func TestReadyProbe_DeadlineCutFirstDialIsNotLastDialErr(t *testing.T) {
	const fakeIOTimeout = "dial tcp 127.0.0.1:1: i/o timeout"
	p := NewReadyProbe(
		WithProbeTimeout(40*time.Millisecond),
		WithRetryInterval(10*time.Second),
	)
	p.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		<-ctx.Done()
		return nil, errors.New(fakeIOTimeout)
	}

	err := p.Run(context.Background(), ProbeRequest{
		Target: staticTarget("tcp", "127.0.0.1:1", nil),
	})
	if err == nil {
		t.Fatal("Run err = nil, want 探活超时错误")
	}
	if errors.Is(err, ErrProbeAborted) {
		t.Errorf("超时错误被误标为 ErrProbeAborted: %v", err)
	}
	if errors.Is(err, context.DeadlineExceeded) == false {
		t.Errorf("一次真实 dial 错误都没拿到时超时错误链应退回 context.DeadlineExceeded: %v", err)
	}
	if strings.Contains(err.Error(), "i/o timeout") {
		t.Errorf("被 deadline 截断的 dial 错误不得充当 lastErr（core#371 回归）: %v", err)
	}
}

// TestReadyProbe_TimeoutKeepsRealDialErrorOverDeadlineCut 契约对照（core#371）：
// 已有一次真实 dial 失败后，后续 dial 被 deadline 截断（返回 DeadlineExceeded）
// 不得覆盖 lastErr——超时错误链仍保留真实根因（ECONNREFUSED 可 Is 直达）。
func TestReadyProbe_TimeoutKeepsRealDialErrorOverDeadlineCut(t *testing.T) {
	p := NewReadyProbe(
		WithProbeTimeout(40*time.Millisecond),
		WithRetryInterval(time.Millisecond),
	)
	calls := 0
	p.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		calls++
		if calls == 1 {
			return nil, syscall.ECONNREFUSED
		}
		<-ctx.Done()
		return nil, context.DeadlineExceeded
	}

	err := p.Run(context.Background(), ProbeRequest{
		Target: staticTarget("tcp", "127.0.0.1:1", nil),
	})
	if err == nil {
		t.Fatal("Run err = nil, want 探活超时错误")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("超时错误链丢失最后一次真实 dial 根因（%%w）: %v", err)
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("错误应说明 timeout: %v", err)
	}
}

// deadlineCutTimeoutErr 模拟 net.Dialer 在总 deadline 到期瞬间返回的
// i/o timeout（net.timeoutError 同款：errors.Is(…, context.DeadlineExceeded) 为真）。
type deadlineCutTimeoutErr struct{}

func (deadlineCutTimeoutErr) Error() string   { return "dial tcp 127.0.0.1:1: i/o timeout" }
func (deadlineCutTimeoutErr) Timeout() bool   { return true }
func (deadlineCutTimeoutErr) Temporary() bool { return true }
func (deadlineCutTimeoutErr) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// TestReadyProbe_DeadlineCutTimeoutErrDoesNotOverwriteRealDialErr 回归：
// net.Dialer 的 fd 内部 deadline 与 probeCtx 的 timer 同刻到期时，dial 可能先
// 返回 i/o timeout 而此刻 probeCtx.Err() 仍为 nil（不是「已取消」判定能挡住
// 的窗口）。该 i/o timeout 属于 deadline 截断产物，不得覆盖此前已记录的真实
// dial 根因（ECONNREFUSED）——否则超时错误链退化成 i/o timeout，消费方按
// errors.Is(…, ECONNREFUSED) 归因失败（2026-12-26 主干 CI 实红现场，fixture 为
// TestReadyProbe_TimeoutOnRefusedPort）。
func TestReadyProbe_DeadlineCutTimeoutErrDoesNotOverwriteRealDialErr(t *testing.T) {
	cases := []struct {
		name   string
		cutErr error
	}{
		// net.timeoutError 同款（errors.Is 匹配 context.DeadlineExceeded）。
		{"context.DeadlineExceeded 类", deadlineCutTimeoutErr{}},
		// net.Dialer 给 fd 设内部 deadline 时 poll 返回的形态（errors.Is 只匹配
		// os.ErrDeadlineExceeded，不匹配 context.DeadlineExceeded）。
		{"os.ErrDeadlineExceeded 类", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewReadyProbe(
				WithProbeTimeout(40*time.Millisecond),
				WithRetryInterval(time.Millisecond),
			)
			calls := 0
			p.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				calls++
				if calls == 1 {
					return nil, syscall.ECONNREFUSED
				}
				// 不等待 ctx.Done()：模拟 fd deadline 先于 ctx timer 到期，
				// 返回时 probeCtx.Err() 仍为 nil 的窗口。
				return nil, tc.cutErr
			}

			err := p.Run(context.Background(), ProbeRequest{
				Target: staticTarget("tcp", "127.0.0.1:1", nil),
			})
			if err == nil {
				t.Fatal("Run err = nil, want 探活超时错误")
			}
			if !errors.Is(err, syscall.ECONNREFUSED) {
				t.Errorf("超时错误链丢失最后一次真实 dial 根因（%%w）: %v", err)
			}
			if strings.Contains(err.Error(), "i/o timeout") {
				t.Errorf("deadline 截断产生的 i/o timeout 不得覆盖真实 dial 根因: %v", err)
			}
		})
	}
}

// TestReadyProbe_WaitGateStartedAfterDeadline Started 在 deadline 之后
// （或已到达时）关闭：成功分支必须复核 deadline，不得把门通过当成功放行
// （core#deep-1223）。
func TestReadyProbe_WaitGateStartedAfterDeadline(t *testing.T) {
	p := NewReadyProbe(WithProbeTimeout(50 * time.Millisecond))
	pastDeadline := time.Now().Add(-time.Millisecond)

	err := p.waitGate(context.Background(), ProbeRequest{Started: closedChan()}, pastDeadline, "127.0.0.1:9", 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "server not started") {
		t.Fatalf("Started 已就绪但 deadline 已过: err = %v, want server not started 超时", err)
	}

	err = p.waitGate(context.Background(), ProbeRequest{Started: closedChan()}, pastDeadline, "", 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no dial target") {
		t.Fatalf("无拨号目标 Started 已就绪但 deadline 已过: err = %v, want no dial target 超时", err)
	}
}
