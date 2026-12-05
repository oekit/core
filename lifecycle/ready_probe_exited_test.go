package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestReadyProbe_NoDialTarget_ExitedBeforeReady 回归审计 F7：无拨号目标 +
// Started=nil 时旧实现直接回调 OnReady 并返回 nil——Exited 已关闭（server
// 启动失败/已退出）仍把死实例注册出去。入口必须非阻塞复核 Exited。
func TestReadyProbe_NoDialTarget_ExitedBeforeReady(t *testing.T) {
	readyCalled := false
	p := NewReadyProbe(WithProbeTimeout(2 * time.Second))
	err := p.Run(context.Background(), ProbeRequest{
		Target:  staticTarget("", "", nil),
		Exited:  closedChan(),
		OnReady: func(context.Context) { readyCalled = true },
	})
	if err == nil {
		t.Fatal("Exited 已关闭时无拨号目标路径必须返回错误，不能静默回调 OnReady")
	}
	if readyCalled {
		t.Error("Exited 已关闭不得回调 OnReady（死实例注册 TOCTOU）")
	}
	if errors.Is(err, ErrProbeAborted) {
		t.Errorf("ctx 未取消时退出复核失败不得标为 ErrProbeAborted: %v", err)
	}
	if !strings.Contains(err.Error(), "exited before ready probe passed") {
		t.Errorf("error should report server exit, got %v", err)
	}
}

// TestReadyProbe_StartedNil_ExitedShortCircuitsDial Started=nil（立即拨号
// 路径）同样要在入口复核 Exited：旧实现对不可达地址会先白等整个探活超时
// （2s）才报 dial 失败，根因被超时伪装。现在应立即可辨地报 server exited。
func TestReadyProbe_StartedNil_ExitedShortCircuitsDial(t *testing.T) {
	addr := probeRefusedAddr(t) // 旧实现会在这里重试到总超时
	readyCalled := false
	p := NewReadyProbe(WithProbeTimeout(2 * time.Second))

	begin := time.Now()
	err := p.Run(context.Background(), ProbeRequest{
		Target:  staticTarget("tcp", addr, nil),
		Exited:  closedChan(),
		OnReady: func(context.Context) { readyCalled = true },
	})
	elapsed := time.Since(begin)

	if err == nil {
		t.Fatal("Exited 已关闭时 Run 必须返回错误")
	}
	if readyCalled {
		t.Error("Exited 已关闭不得回调 OnReady")
	}
	if !strings.Contains(err.Error(), "exited before ready probe passed") {
		t.Errorf("error should report server exit instead of dial timeout, got %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Errorf("入口 Exited 复核未生效：耗时 %s（接近探活总超时，根因被超时伪装）", elapsed)
	}
}

// TestReadyProbe_DialLoopPostConnectExited 直接驱动 dialLoop 的「建连后
// 复核」分支（Run 入口复核会在预关闭 Exited 时先行拦截，这里保留该分支
// 的独立覆盖：Exited 在 dial 进行中被关闭的窗口仍须报 connected-but-exited
// 且不回调）。
func TestReadyProbe_DialLoopPostConnectExited(t *testing.T) {
	_, addr := probeOpenListener(t)
	readyCalled := false
	p := NewReadyProbe(WithProbeTimeout(2 * time.Second))
	err := p.dialLoop(context.Background(), ProbeRequest{
		Exited:  closedChan(),
		OnReady: func(context.Context) { readyCalled = true },
	}, time.Now().Add(2*time.Second), "tcp", addr, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "connected but server already exited") {
		t.Fatalf("dialLoop err = %v, want connected but server already exited", err)
	}
	if readyCalled {
		t.Error("建连后复核到退出不得回调 OnReady")
	}
}

// TestReadyProbe_CallOnReadyRechecksExited 确定性交错：Exited 在门通过之后、
// 回调之前关闭（waitGate 与 OnReady 之间的 TOCTOU 窗口）。直接驱动回调
// 出口，不依赖 goroutine 调度时序：复核必须拦下回调并返回错误。
func TestReadyProbe_CallOnReadyRechecksExited(t *testing.T) {
	readyCalled := false
	p := NewReadyProbe()
	err := p.callOnReady(context.Background(), ProbeRequest{
		Exited:  closedChan(),
		OnReady: func(context.Context) { readyCalled = true },
	}, "127.0.0.1:9")
	if err == nil {
		t.Fatal("Exited 在回调前关闭时必须返回错误（门通过 → 回调窗口的 TOCTOU）")
	}
	if readyCalled {
		t.Error("Exited 在回调前关闭不得执行 OnReady")
	}
}

// TestReadyProbe_CallOnReadyRechecksContext 同一出口复核 ctx：门通过后关停
// 信号到达，不得再执行就绪回调（返回 ErrProbeAborted，预期路径）。
func TestReadyProbe_CallOnReadyRechecksContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	readyCalled := false
	p := NewReadyProbe()
	err := p.callOnReady(ctx, ProbeRequest{
		OnReady: func(context.Context) { readyCalled = true },
	}, "")
	if !errors.Is(err, ErrProbeAborted) {
		t.Fatalf("ctx 已取消时回调出口 err = %v, want ErrProbeAborted", err)
	}
	if readyCalled {
		t.Error("ctx 已取消不得执行 OnReady")
	}
}
