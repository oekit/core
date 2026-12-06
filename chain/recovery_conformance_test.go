package chain_test

import (
	"context"
	"errors"
	"runtime/debug"
	"testing"
	"time"

	"github.com/oekit/core/chain"
	"github.com/oekit/pkg/errors/panictest"
)

// TestPanicErrorConformance 用 pkg 的共享契约套件钉住 core/chain.PanicError
// 对调用方的可观测语义：两条自有捕获路径（Recovery 直收、Timeout 的
// goroutine 收编）必须与 pkg 规范载体同语义——errors.As 可判定、panic 值
// 身份保持、非空栈、nil/typed-nil 安全、panic(err) 身份透传。
//
// 本包生产仍保持 stdlib-only（不 import pkg）：契约套件只在 _test.go 消费，
// 测试依赖不进入生产依赖图。
func TestPanicErrorConformance(t *testing.T) {
	panictest.Run(t, panictest.Checks{
		Name: "core/chain.PanicError",
		Captures: []panictest.Capture{
			{
				// Recovery 直收：下游 panic 在调用方 goroutine 的 defer 里收编。
				Name: "Recovery",
				Do: func(value any) error {
					h := chain.Recovery()(func(context.Context, any) (any, error) {
						panic(value)
					})
					_, err := h(context.Background(), nil)
					return err
				},
			},
			{
				// Timeout 收编：下游在独立 goroutine 执行，由 Timeout 自己
				// recover 成 *PanicError 回传（canonical Recovery+Timeout 组合）。
				Name: "Timeout",
				Do: func(value any) error {
					h := chain.Finalize(
						func(context.Context, any) (any, error) { panic(value) },
						chain.Recovery(),
						chain.Timeout(time.Second),
					)
					_, err := h(context.Background(), nil)
					return err
				},
			},
		},
		// core/chain 没有导出构造器；载体字段直接可构造。nil 输入在此
		// 走「nil-Value 载体」语义（套件同时接受 nil 返回与 nil-Value 载体）。
		New: func(value any) error {
			return &chain.PanicError{Value: value, Stack: string(debug.Stack())}
		},
		Value: func(err error) any {
			var pe *chain.PanicError
			if errors.As(err, &pe) {
				return pe.Value
			}
			return nil
		},
		Stack: func(err error) string {
			var pe *chain.PanicError
			if errors.As(err, &pe) {
				return pe.Stack
			}
			return ""
		},
		As: func(err error) bool {
			var pe *chain.PanicError
			return errors.As(err, &pe)
		},
	})
}
