package lifecycle

import (
	"context"
	"testing"
	"time"
)

// TestManagerAddResourceTimeout_BudgetIsolated 钉住 core#227：
// AddResourceTimeout 的预算必须**独立生效**，不被 Manager 默认超时封顶。
// 默认超时故意设得远小于资源预算——若实现忽略 timeout（或误用默认值），
// closer 会立刻拿到已取消的 ctx，测试失败。
func TestManagerAddResourceTimeout_BudgetIsolated(t *testing.T) {
	const (
		defaultTimeout = 5 * time.Millisecond
		resourceBudget = 120 * time.Millisecond
	)

	m := New(defaultTimeout)

	var (
		deadlineAtEntry time.Duration
		hasDeadline     bool
	)
	m.AddResourceTimeout("slow", resourceBudget, func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		hasDeadline = ok
		if ok {
			deadlineAtEntry = time.Until(deadline)
		}
		<-ctx.Done()
		return ctx.Err()
	})

	start := time.Now()
	m.Shutdown(context.Background())
	elapsed := time.Since(start)

	if !hasDeadline {
		t.Fatal("budgeted closer must receive a ctx with deadline")
	}
	if deadlineAtEntry <= defaultTimeout*2 {
		t.Fatalf("budget = %v at closer entry, want close to %v (Manager default %v must not cap per-resource budget)",
			deadlineAtEntry, resourceBudget, defaultTimeout)
	}
	if elapsed < resourceBudget*3/4 {
		t.Fatalf("shutdown returned after %v, want >= ~%v (per-resource budget not applied)", elapsed, resourceBudget)
	}
}
