package lifecycle

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/oekit/core/internal/logkey"
	"github.com/oekit/pkg/contextx"
	pkgerrors "github.com/oekit/pkg/errors"
)

// defaultLogger 是 Manager 未注入 WithLogger 时的内部日志出口。
// 使用 stdlib slog（component=shutdown），保证 lifecycle 包零外部依赖。
func defaultLogger() *slog.Logger {
	return slog.Default().With("component", "shutdown")
}

// logSink 是 Manager 内部日志出口的最小接口：*slog.Logger 与 logx.Logger
// 的方法签名兼容（`...any` 键值对），二者均可直接作为实现。
type logSink interface {
	Info(msg string, keysAndValues ...any)
	Warn(msg string, keysAndValues ...any)
	Error(msg string, keysAndValues ...any)
}

// safeLog 是 Manager 全部日志调用的唯一出口：宿主注入的 logSink（WithLogger
// 接受任意 slog.Handler，第三方日志 SDK 内部错误 / 并发 map 写 / 序列化故障
// 都可能让它 panic）在 Handle 内 panic 时，不把「打日志」变成关停流程的
// 致命点——panic 就地收编为合成错误（进 Errors()，并降级写 stderr 留痕），
// 关停继续往下走。
//
// 为什么必须隔离（F2）：关停主路径上的首个 Info 在 sync.Once 体内，panic
// 直接炸穿 Shutdown——0 个 closer 执行、Errors() 空、Once 已消费导致后续
// 调用静默 no-op，进程留在「已停收请求、资源全没关」的半死状态。收编单源
// 与 runFunc/runCloser 同款：pkg/errors.Recovered（core#136），panic 值身份
// 经 Unwrap 保留（errors.Is 可直达注入的哨兵）。
//
// 记账走 errMu 而非 m.mu：日志调用点在关停路径上分布很广，本方法必须能在
// 任何锁状态下安全调用（尤其未来若在 m.mu 内补日志，不能死锁）。
func (m *Manager) safeLog(level slog.Level, msg string, keysAndValues ...any) {
	defer func() {
		if perr := pkgerrors.Recovered(recover()); perr != nil {
			m.recordLogPanic(msg, perr)
		}
	}()
	switch level {
	case slog.LevelWarn:
		m.logger.Warn(msg, keysAndValues...)
	case slog.LevelError:
		m.logger.Error(msg, keysAndValues...)
	default:
		m.logger.Info(msg, keysAndValues...)
	}
}

// recordLogPanic 把日志出口的 panic 记为关停错误（Errors() 可观测），并
// 尽力在宿主日志面补一条 Warn：仅某一级/某类消息会 panic 的 sink（例如
// Info 炸、Warn 正常）经这一条仍能留下现场——补记自身再 panic 也绝不能
// 逃出收编出口（内层 recover 无条件吞掉）。最后降级写 stderr：整个日志
// 管线都坏掉时，os.Stderr 是唯一可靠的留痕通道（写失败仅忽略）。
func (m *Manager) recordLogPanic(msg string, perr error) {
	err := pkgerrors.Wrapf(perr, "log sink panicked while logging %q", msg)
	m.errMu.Lock()
	m.shutdownErrs = append(m.shutdownErrs, err)
	m.errMu.Unlock()
	func() {
		defer func() { _ = recover() }()
		m.logger.Warn("log sink panicked (isolated)", logkey.Err, err, "original_message", msg)
	}()
	_, _ = fmt.Fprintf(os.Stderr, "lifecycle: %v\n", err)
}

// ManagerOption 配置 Manager 的函数选项。
type ManagerOption func(*Manager)

// WithLogger 注入宿主 slog.Logger：Manager 内部日志（含 job 名等结构化字段）
// 写入该 logger，便于与宿主日志体系统一采集、告警。
// 未注入时保持默认行为（stdlib slog，component=shutdown）。
// 传入 nil 等同未注入。
func WithLogger(l *slog.Logger) ManagerOption {
	return func(m *Manager) {
		if l != nil {
			m.logger = l
		}
	}
}

// Manager 管理优雅关闭的资源。
type Manager struct {
	jobs         []job
	timeout      time.Duration
	drainTimeout time.Duration
	once         sync.Once
	mu           sync.Mutex
	teardowns    []func()

	// errMu 只保护 shutdownErrs：与 mu 解耦，使日志 panic 的记账（safeLog）
	// 不依赖调用点的持锁状态（见 safeLog 的论证）。
	errMu        sync.Mutex
	shutdownErrs []error

	shutdownDone atomic.Bool
	logger       logSink
	jobSeq       int64 // 任务注册序（mu 保护）：同阶段内的执行位次来源

	// 引用计数和请求阻断
	refCount  atomic.Int64
	accepting atomic.Bool
	acqMu     sync.Mutex // 保护 Acquire 与 Shutdown 之间的原子性
}

// defaultDrainTimeout 是 drain 阶段未显式配置时的默认等待时长。
const defaultDrainTimeout = 30 * time.Second

type job struct {
	name    string
	closer  func(ctx context.Context) error
	timeout time.Duration
	phase   Phase // 所属阶段（数值序 = 跨阶段执行序）
	seq     int64 // 注册序（同阶段内的执行位次；逆序阶段取大者）
}

// New 创建一个关闭管理器。defaultTimeout 是默认的单个资源关闭超时；
// **0 表示关闭任务不设超时**（显式无超时，core#86）——此前 New(0) 会让
// context.WithTimeout(ctx, 0) 立即到期，所有用默认超时的关闭任务拿到
// 已取消的 context，资源实际未关却对外打「shutdown completed」。
// 可选 WithLogger 注入宿主日志；不传则使用 stdlib slog。
func New(defaultTimeout time.Duration, opts ...ManagerOption) *Manager {
	m := &Manager{
		timeout: defaultTimeout,
		logger:  defaultLogger(),
	}
	m.accepting.Store(true)
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Acquire 请求许可（返回 false 表示正在停机）。
// 在处理请求前调用，成功时必须调用 Release。
// 使用 acqMu 保证 accept 检查与 refCount 递增的原子性，
// 避免与 Shutdown 之间的竞态窗口。
func (m *Manager) Acquire() bool {
	m.acqMu.Lock()
	defer m.acqMu.Unlock()
	if !m.accepting.Load() {
		return false
	}
	m.refCount.Add(1)
	return true
}

// Release 释放请求许可。
// 在请求处理完成后调用。
//
// 幂等护栏（core#190）：refCount 已归零后再调用（重复 Release / 未配对的
// 释放）不把计数推成负数——负数会让 waitForRequests 的 `<=0` 判据把
// 「在飞请求仍在跑」误判成「已全部排空」，Drain 提前返回、Shutdown 收尾
// 早于真实静止。CAS 循环保证并发释放下也不越界。
func (m *Manager) Release() {
	for {
		cur := m.refCount.Load()
		if cur <= 0 {
			return
		}
		if m.refCount.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// GetRefCount 获取当前进行中的请求数（用于监控）。
func (m *Manager) GetRefCount() int64 {
	return m.refCount.Load()
}

// IsAccepting 是否正在接受新请求。
func (m *Manager) IsAccepting() bool {
	return m.accepting.Load()
}

// Add 注册一个需要在关闭时清理的资源。
// timeout 传 0 使用 Manager 的默认超时；默认超时也为 0（New(0)）或 timeout
// 为负时，任务**不设超时**——closer 拿到的 context 不会带 deadline，跑多久
// 都等它返回（core#86：0 曾被直接喂给 context.WithTimeout，立即到期，资源
// 未关却对外报「shutdown completed」）。0/负数 = 显式无超时，与
// SetDrainTimeout 的「负数不限时」口径对齐。
//
// 任务落 PhaseDefault 阶段（与其它 PhaseDefault 任务一起按注册顺序执行，
// 先于一切显式阶段任务）；需要把任务放进明确关停窗口（钩子窗/资源关闭窗/
// 后台排空窗/收尾窗）时用 AddInPhase。
//
// 关停期间注册（core#116）：Shutdown 已开始后经 Add 登记的任务**不会被
// 静默漏调**——Shutdown 按收敛循环执行（每轮锁内取增量、锁外执行，直到
// 取空），执行期间 Add 的任务会被本次关停补齐执行、顺序保持注册序；仅
// 「最后一批任务执行完毕后的收尾瞬间」并发注册的极端时序仍可能漏掉——
// 关停开始后不应再注册资源，延迟拿到反注册句柄（nacos 延迟注册）的场景
// 应在已注册 closer 的执行期内完成登记。
func (m *Manager) Add(name string, closer func(ctx context.Context) error, timeout time.Duration) {
	m.addJob(PhaseDefault, name, closer, timeout)
}

// AddInPhase 把任务注册进指定关停阶段（Phase）：跨阶段按 Phase 数值序
// 分窗执行，同阶段内按注册顺序消费——例外是 PhaseClose 按注册**逆序**
// 消费（后注册的资源先释放，资源释放惯例，见 Phase 文档）。
// timeout 语义与 Add 逐字一致（0 用 Manager 默认预算；默认预算也为 0 或
// timeout 为负时不设预算，core#86）。
//
// 与 Add 的关系：Add 恒落 PhaseDefault（普通任务窗，先于一切显式阶段），
// 行为逐字不变；本方法是阶段编排的显式入口——bootstrap.App 的第二份资源
// 表即经本方法并入 Manager（治理审计 2026-11-28 §三-D4：关停顺序语义
// 从「文档约定」改为「结构保证」）。
//
// 关停期间注册（core#116 口径的阶段化推广）：Shutdown 已开始后登记的
// 任务不会被静默漏调——所属阶段尚未轮到时按位次在窗内补齐执行（如
// PhaseClose 执行期内注册的资源 closer 仍在本窗内按逆序补跑）；所属阶段
// 已过时按「尽早补跑」执行（排在当前正在执行的任务之后，不再保留原窗位），
// 结果（成功/失败）与正常任务同口径进日志与 Errors()。仅「最后一个任务
// 执行完毕后的收尾瞬间」并发注册的极端时序仍可能漏掉（与 Add 同一取舍）。
func (m *Manager) AddInPhase(phase Phase, name string, closer func(ctx context.Context) error, timeout time.Duration) {
	m.addJob(phase, name, closer, timeout)
}

// addJob 是 Add / AddInPhase 的单源入口：预算归一（0 用默认）+ 注册序
// 分配，mu 保护 jobSeq 与 jobs 的追加。
func (m *Manager) addJob(phase Phase, name string, closer func(ctx context.Context) error, timeout time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if timeout == 0 {
		timeout = m.timeout
	}
	m.jobSeq++
	m.jobs = append(m.jobs, job{name: name, closer: closer, timeout: timeout, phase: phase, seq: m.jobSeq})
}

// AddCloser 注册一个 io.Closer 资源。
func (m *Manager) AddCloser(name string, closer interface{ Close() error }, timeout time.Duration) {
	m.Add(name, func(_ context.Context) error { return closer.Close() }, timeout)
}

// AddResourceTimeout 实现 [ResourceAdderWithTimeout]：注册一个带独立关停
// 预算的资源（core#227）。参数顺序与 bootstrap.App.AddResourceTimeout
// 逐字一致（name, timeout, closer），两个实现可直接互换。
//
// timeout 语义同 Add：>0 为该资源的独立预算；0 使用 Manager 的默认超时；
// 默认超时也为 0 或 timeout 为负时不设超时。Manager 的 per-job 预算从
// Background 派生、彼此隔离——单个资源超时不会挤占后续资源的预算。
func (m *Manager) AddResourceTimeout(name string, timeout time.Duration, closer func(ctx context.Context) error) {
	m.Add(name, closer, timeout)
}

// AddTeardown 注册一个无参数的清理函数（不接受 context，不返回 error）。
// 关停期间注册的口径与 Add 相同（core#116）：teardown 执行期间经
// AddTeardown 登记的函数会被本次关停补齐执行，不静默漏调。
func (m *Manager) AddTeardown(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.teardowns = append(m.teardowns, fn)
}

// Listen 监听系统信号，收到信号后执行**优雅关闭**：
// 停止接受新请求 → 排空在飞请求（Drain）→ 执行 teardown/closer。
// 会阻塞直到排空完成、所有资源关闭完成或各自超时。
//
// 为什么必须排空：Shutdown 只「停收新请求 + 跑清理任务」，**不等
// refCount 归零**。用 Acquire/Release 管理请求生命周期的服务若直接
// Shutdown，会在在飞请求还握着资源时把资源关掉——请求报错、连接被重置。
// 此前 Listen 正是直接调 Shutdown，而 Drain 的文档要求它插在「停收新请求
// 之后、关资源之前」，阻塞式的 Listen 却没给调用方任何插入位置 ⇒ 按推荐
// 用法接 Listen 的服务**永远不排空**。
//
// 排空时长由 SetDrainTimeout 控制（默认 30s）。
//
// **未显式传 signals 时的默认信号集合是 {os.Interrupt, syscall.SIGTERM}**
// （core#231）：SIGINT 覆盖本地 Ctrl-C，SIGTERM 覆盖 K8s / 容器编排器的
// 标准终止信号。此前默认只捕 os.Interrupt，K8s 下 SIGTERM 不触发优雅关停
// （进程直接退出，drain / 资源反注册 / DB flush 全部不执行）。
// 显式传入 signals 时按传入集合监听（不叠加默认值）。
//
// **第二枪语义覆盖两个阶段（core#142）**：① 排空期间再收到一个信号
// （编排器连发两次 SIGTERM、运维连按两次 Ctrl-C）立即放弃等待并进入资源
// 关闭——第二枪的语义就是「别等了，现在就关」；② **资源关闭执行期**再收到
// 一个信号则强制中止关停：正在执行的 closer 收到 context 取消（能否立即
// 返回取决于 closer 是否尊重 ctx），尚未开始的任务**全部跳过**并逐个记入
// Errors()（"skipped, shutdown aborted by signal"），终态日志打
// "shutdown aborted by signal"（与正常 "shutdown completed" 可区分）。
// Go 无法硬中断运行中的 goroutine——第二枪给的是「取消 + 不再启动后续
// 任务」，彻底卡死的 closer 仍需编排器 SIGKILL 兜底。
func (m *Manager) Listen(signals ...os.Signal) {
	if len(signals) == 0 {
		signals = defaultListenSignals()
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, signals...)
	// **必须 Stop**：signal.Notify 会把对应信号的默认行为（终止进程）关掉。
	// 不 Stop 的话，Listen 返回后这些信号仍被捕获进这个没人读的 channel ⇒
	// **第二次 Ctrl-C / 容器 SIGTERM 不再能终止进程**，编排器只能升级到
	// SIGKILL 才能收尸。
	defer signal.Stop(ch)
	m.listenLoop(ch)
}

// defaultListenSignals 返回 Listen 未显式指定信号时的默认集合
// （core#231）：Ctrl-C 的 SIGINT + 容器编排器（K8s 等）的 SIGTERM。
// 每次调用返回新切片，调用方改写不会污染后续调用。
func defaultListenSignals() []os.Signal {
	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

// listenLoop 是 Listen 的心跳：等第一个信号 → 停收新请求 → 排空 → 关闭资源。
// 抽成独立方法（而非内联在 Listen 里）是为了让「信号 → 排空 → 关闭」这段
// **顺序契约**能被单元测试直接驱动：测试只需自己往 ch 里塞信号，
// 不必真的 kill 进程（真信号在 register 完成前送达会按默认行为终止进程，
// 那样的测试既不可靠也不安全）。
func (m *Manager) listenLoop(ch <-chan os.Signal) {
	sig := <-ch
	m.safeLog(slog.LevelInfo, "received signal", "signal", sig)

	// 顺序不可颠倒：先停收新请求，再排空。accepting 仍为 true 时 refCount
	// 会持续被新请求抬起 ⇒ drain 永远等不到归零（只能在 drainTimeout 上
	// 空等到超时，等于没排空）。
	m.stopAccepting()
	m.drainWithSignal(ch)

	m.shutdownWithSignal(ch)
}

// shutdownWithSignal 在信号驱动路径上执行资源关闭（core#142）：关闭执行期
// 再收到一个信号（第二枪）即强制中止——在跑的 closer 收到 ctx 取消（能否
// 立即返回取决于 closer 是否尊重 ctx），尚未开始的任务全部跳过并记入
// Errors()。公开的 Shutdown 语义不变（ctx 只传播取消、不跳任务）——
// 第二枪中止是 Listen 信号编排的专属行为。
// 并发语义与 Shutdown 一致：经 once 幂等，已有一次关停在跑/完成时本调用
// no-op（此时不启动第二枪观察 goroutine）。
func (m *Manager) shutdownWithSignal(abort <-chan os.Signal) {
	m.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// 第二枪观察 goroutine：收到信号 → 取消 ctx（在飞 closer 经
		// context.AfterFunc 同步收到取消）+ 关闭 aborted 旗标（任务间检查
		// 跳过剩余任务）。
		// AGENTS.md:30 豁免说明（core#150 同款口径）：core 引
		// concurrency/async 会把本仓矩阵内依赖从 [pkg] 扩为 [concurrency,
		// pkg]，牵动矩阵文档 wave 与地板联动，单点修复不做该扩展；改用
		// 仓内 panic 收编单源 pkg/errors.Recovered 内联（dispatchLoop/
		// runFunc/runCloser 同款）。体内无用户注入面（channel 读 + cancel），
		// recover 是兜底护栏。
		aborted := make(chan struct{})
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			defer func() {
				if perr := pkgerrors.Recovered(recover()); perr != nil {
					m.safeLog(slog.LevelWarn, "shutdown signal watcher panicked (isolated)", logkey.Err, perr.Error())
				}
			}()
			select {
			case sig := <-abort:
				m.safeLog(slog.LevelWarn, "received signal during shutdown, aborting remaining close tasks", "signal", sig)
				// 先关旗标再取消：aborted 关闭 → cancel → closer 观察到取消
				// → 主循环回到任务间检查——这条 happens-before 链保证任何
				// 「因取消而返回」的时点，跳过旗标已可见（反序则存在主循环
				// 先于旗标关闭到达检查点的窗口，剩余任务会被误执行）。
				close(aborted)
				cancel()
			case <-stop:
			}
		}()

		m.runShutdown(ctx, aborted)
	})
}

// stopAccepting 停止接受新请求（幂等）。
// Acquire 与 Shutdown/Listen 共用此入口，保证「读 accepting」与
// 「refCount 递增」互斥，不会漏算正在进行中的请求。
func (m *Manager) stopAccepting() {
	m.acqMu.Lock()
	m.accepting.Store(false)
	m.acqMu.Unlock()
}

// drainWithSignal 阻塞式排空在飞请求；abort 上收到信号即放弃等待。
func (m *Manager) drainWithSignal(abort <-chan os.Signal) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	drained := make(chan struct{})
	go func() {
		// AGENTS.md:30「禁止裸 go func」的注释豁免（core#150）：本仓矩阵内
		// 依赖只有 pkg，引 concurrency/async.GoSafe 会把依赖面扩为
		// [concurrency, pkg]（牵动矩阵总览表 doc wave 与地板联动），单点
		// 修复不值当——改用仓内 panic 收编单源 pkg/errors.Recovered 内联
		// （watcher.dispatchLoop / runFunc / runCloser 同款）。panic 面是
		// 真实的：Drain → waitForRequests 会调用注入的 logSink（WithLogger
		// 接受宿主实现，可 panic），关停路径被宿主 logger 打崩是最坏时机的
		// 进程 abort。defer 顺序：recover 先注册后执行、close(drained) 最后
		// 执行 ⇒ panic 也会唤醒 select 侧（排空视为已结束，继续关资源）。
		defer close(drained)
		defer func() {
			if perr := pkgerrors.Recovered(recover()); perr != nil {
				m.safeLog(slog.LevelWarn, "drain goroutine panicked (isolated)", logkey.Err, perr.Error())
			}
		}()
		m.Drain(ctx)
	}()

	select {
	case <-drained:
	case sig := <-abort:
		m.safeLog(slog.LevelWarn, "received signal during drain, closing anyway",
			"signal", sig, "pending", m.GetRefCount())
		cancel()
		<-drained // 等 Drain 观察到取消并返回，避免与其日志/状态竞争
	}
}

// Shutdown 执行所有注册的清理任务。
// 执行序：teardowns（注册顺序）→ jobs 按 (阶段, 注册序) 择优——跨阶段按
// Phase 数值序分窗（见 Phase），同阶段内按注册顺序（PhaseClose 按注册
// 逆序）；仅经 Add 注册（全部落 PhaseDefault）时即注册顺序，与阶段化之前
// 逐字一致。每个任务拥有独立的超时预算（从 Background 派生），前序任务
// 的耗时不会挤占后续任务的超时。ctx 仅作为取消信号传播到正在执行的任务
// （外部取消/超时会中止当前任务），不作为任务间共享的总预算；需要全局
// 兜底时请为每个任务设置合理超时（Add 的 timeout 参数）。
// 任务 panic 被隔离为错误记录，不会中断剩余清理。
// 关停执行期间经 Add / AddInPhase / AddTeardown 新注册的任务同样会被补齐
// 执行（收敛循环，core#116），不静默漏调——见 Add / AddInPhase 的 godoc。
// 多次调用是安全的，只有第一次调用会执行清理。
//
// 注意 ctx 的语义边界（core#142）：ctx 取消**不会**让剩余任务被跳过——
// 它只中止当前正在执行的任务，后续任务照常补齐执行（与「收敛循环不漏调」
// 的承诺一致）；「收到信号即跳过剩余任务」的强制语义只存在于信号驱动的
// Listen 路径（见 Listen 第二枪语义）。
func (m *Manager) Shutdown(ctx context.Context) {
	// core#191：nil ctx = Background（#159 全仓口径，单源收敛到
	// pkg/contextx.OrBackground）——nil 进 ctx.Done() 直接解引用 panic。
	ctx = contextx.OrBackground(ctx)
	m.once.Do(func() {
		m.runShutdown(ctx, nil)
	})
}

// runShutdown 是 Shutdown 的实体（once 内执行）：teardown 收敛循环取任务、
// 锁外执行（core#116）；jobs 按 (阶段, 注册序) 择优摘除、锁外执行
// （core#265，见 nextJob），任务间检查 aborted 旗标——Listen 路径的第二枪
// 把 aborted 关闭后（core#142），尚未开始的任务不再启动、逐个记为
// skipped；nil aborted（公开 Shutdown 路径）永不中止。
func (m *Manager) runShutdown(ctx context.Context, aborted <-chan struct{}) {
	// 1. 停止接受新请求（与 Acquire 互斥，确保不会有请求被漏算）
	m.stopAccepting()
	m.safeLog(slog.LevelInfo, "stopped accepting new requests")

	// teardown 游标提前到函数级：abortShutdown 需要把「未消费的剩余
	// teardown」按同一游标口径记为 skipped（core#142）。jobs 侧无游标：
	// 消费制是「择优摘除」（见 nextJob），剩余任务 = 仍留在 m.jobs 里的
	// 全部，abortShutdown 直接清点它们。
	teardownDone := 0

	// 2. 执行 teardowns —— 收敛循环（core#116）：每轮锁内取「尚未执行的
	// 尾部增量」、锁外执行，直到一轮取空。此前是入口处一次性快照，
	// 快照拷贝之后经 AddTeardown 追加的函数被静默漏调（零日志零错误）。
	for {
		batch := pendingBatch(&m.mu, &m.teardowns, &teardownDone)
		if len(batch) == 0 {
			break
		}
		for idx, fn := range batch {
			if abortRequested(aborted) {
				// 游标回退：本批未执行的（idx 起）交由 abortShutdown 统一
				// 记账为 skipped，不静默消失（core#142）。
				teardownDone -= len(batch) - idx
				m.abortShutdown(&teardownDone)
				return
			}
			if err := runFunc("teardown", fn); err != nil {
				m.errMu.Lock()
				m.shutdownErrs = append(m.shutdownErrs, err)
				m.errMu.Unlock()
				m.safeLog(slog.LevelError, "teardown failed", logkey.Err, err)
			}
		}
	}

	// 3. 执行 closer jobs —— 按 (阶段, 注册序) 择优摘除执行（core#265）：
	// 跨阶段按 Phase 数值序分窗，同阶段内按注册序（PhaseClose 逆序）。
	// closer 执行期间经 Add / AddInPhase 登记的任务（nacos 延迟注册的
	// 反注册句柄）在后续择优中被补齐执行、不静默漏调（core#116 口径的
	// 阶段化推广，见 AddInPhase godoc），失败与普通任务同口径进
	// shutdownErrs。abort 探测在摘除**之前**：被摘除的任务必定真的执行，
	// 「已摘除却因 abort 未跑」的任务不会从记账面消失。
	for {
		if abortRequested(aborted) {
			m.abortShutdown(&teardownDone)
			return
		}
		j, ok := m.nextJob()
		if !ok {
			break
		}
		if err := m.runCloser(j, ctx); err != nil {
			m.errMu.Lock()
			m.shutdownErrs = append(m.shutdownErrs, pkgerrors.Wrapf(err, "%s", j.name))
			m.errMu.Unlock()
			m.safeLog(slog.LevelError, "resource close failed", "resource", j.name, logkey.Err, err)
		} else {
			m.safeLog(slog.LevelInfo, "resource closed", "resource", j.name)
		}
	}

	m.shutdownDone.Store(true)
	m.safeLog(slog.LevelInfo, "shutdown completed")
}

// abortRequested 非阻塞探测第二枪（core#142）。nil 通道 = 公开 Shutdown
// 路径，永不中止。
func abortRequested(aborted <-chan struct{}) bool {
	if aborted == nil {
		return false
	}
	select {
	case <-aborted:
		return true
	default:
		return false
	}
}

// abortShutdown 把被第二枪跳过的剩余任务逐个记账（core#142）：跳过不是
// 静默的——每条进 Errors()（"skipped, shutdown aborted by signal"）并打
// Warn，运维从关停报告能看出哪些资源没关成、需要 SIGKILL 后补。记账构造
// 两侧同族统一：pkgerrors.Newf("%s: skipped, shutdown aborted by signal",
// label)——teardown 侧 label 恒为 "teardown"（与 runFunc("teardown", …)
// 的 panic 包装口径一致），jobs 侧 label 是资源名；Errors() 消费方可按
// 后缀子串聚合。teardown 侧沿用前缀游标（消费序 = 切片序）；jobs 侧的
// 消费制是「择优摘除」（见 nextJob），剩余任务 = 仍留在 m.jobs 里的全部
// （含全部阶段），清点后整体置空——本次关停已收敛，不会再有任务执行。
// 收尾 shutdownDone 置位（后续 Shutdown 调用 no-op），终态日志
// "shutdown aborted by signal" 与正常 "shutdown completed" 可区分。
func (m *Manager) abortShutdown(teardownDone *int) {
	for {
		batch := pendingBatch(&m.mu, &m.teardowns, teardownDone)
		if len(batch) == 0 {
			break
		}
		for range batch {
			err := pkgerrors.Newf("%s: skipped, shutdown aborted by signal", "teardown")
			m.errMu.Lock()
			m.shutdownErrs = append(m.shutdownErrs, err)
			m.errMu.Unlock()
			m.safeLog(slog.LevelWarn, "teardown skipped by shutdown abort")
		}
	}
	m.mu.Lock()
	remaining := m.jobs
	m.jobs = nil
	m.mu.Unlock()
	for _, j := range remaining {
		err := pkgerrors.Newf("%s: skipped, shutdown aborted by signal", j.name)
		m.errMu.Lock()
		m.shutdownErrs = append(m.shutdownErrs, err)
		m.errMu.Unlock()
		m.safeLog(slog.LevelWarn, "resource close skipped by shutdown abort", "resource", j.name)
	}
	m.shutdownDone.Store(true)
	m.safeLog(slog.LevelWarn, "shutdown aborted by signal")
}

// nextJob 锁内选出并摘除下一个待执行任务：跨阶段取 Phase 数值序最小者，
// 同阶段内按注册序取位次最小者——PhaseClose 例外，取位次**最大**者
// （注册逆序消费：后注册的资源先释放，见 Phase.Close 文档）。
//
// 摘除制（而非前缀游标）是阶段化的结构性需要：消费序不再与切片序一致
// （晚注册任务可能按阶段序插到既有任务之前执行），前缀游标无法表达。
// 每轮只摘一个、执行在锁外——closer 执行期间经 Add/AddInPhase 新登记的
// 任务在下一轮择优中被看见（收敛语义，core#116），n 小时择优扫描开销
// 可忽略（关停任务是十量级，不是热路径）。
func (m *Manager) nextJob() (job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.jobs)
	if n == 0 {
		return job{}, false
	}
	best := 0
	for i := 1; i < n; i++ {
		b, c := m.jobs[best], m.jobs[i]
		if c.phase != b.phase {
			if c.phase < b.phase {
				best = i
			}
			continue
		}
		if b.phase.reverse() {
			if c.seq > b.seq {
				best = i
			}
		} else if c.seq < b.seq {
			best = i
		}
	}
	j := m.jobs[best]
	m.jobs = append(m.jobs[:best], m.jobs[best+1:]...)
	return j, true
}

// pendingBatch 取「*src 中尚未消费的尾部增量」快照并推进 done 游标，锁内
// 完成（core#116 收敛循环的原语）。*src 只追加不收缩（Add/AddTeardown 均
// append-only，追加可能重分配底层数组但不动已有元素），done 之前的前缀已
// 全部执行、下标稳定；快照在锁内拷出，执行在锁外进行——与 Add 的 append
// 及消费方回调（可能在 closer 执行期内再 Add）互不持锁，无死锁、无竞争。
// 每轮取空即返回 nil，调用方据此结束循环。
func pendingBatch[T any](mu *sync.Mutex, src *[]T, done *int) []T {
	mu.Lock()
	defer mu.Unlock()
	n := len(*src)
	if *done >= n {
		return nil
	}
	batch := make([]T, n-*done)
	copy(batch, (*src)[*done:])
	*done = n
	return batch
}

// runFunc 执行无参清理函数并隔离 panic：panic 会跳过剩余清理任务，
// 且 sync.Once 视其为已完成，导致后续 Shutdown 静默 no-op。
//
// panic 值收编单源走 pkg/errors.Recovered（core#136）：panic 值本身是
// error 时身份不丢（Unwrap 透传，errors.Is/As 可直达业务侧 panic 出去的
// 原始错误——closer 以 panic(err) 失败是常见写法，此前 %v 拍平后部署
// 门禁/审计无法定位原始错误类）；文本形态从 "panicked: %v" 变为
// "panic: %T: %v"（*PanicError.Error()，panic 值类型信息恒在场）。
func runFunc(name string, fn func()) (err error) {
	defer func() {
		if perr := pkgerrors.Recovered(recover()); perr != nil {
			err = pkgerrors.Wrapf(perr, "%s", name)
		}
	}()
	fn()
	return nil
}

// runCloser 执行单个 closer 任务：独立超时预算 + 父 context 取消传播 + panic 隔离。
// panic 收编同 runFunc（pkg/errors.Recovered 单源，core#136）。
func (m *Manager) runCloser(j job, parent context.Context) (err error) {
	defer func() {
		if perr := pkgerrors.Recovered(recover()); perr != nil {
			err = pkgerrors.Wrapf(perr, "%s", j.name)
		}
	}()

	// 独立预算：从 Background 派生，前序任务的耗时不会挤占本任务的超时。
	// timeout <= 0 = 显式无超时（core#86）：WithTimeout(ctx, 0) 会立即到期，
	// 每个 closer 拿到的都是已取消的 context——资源未关却对外报 completed。
	jobCtx, cancel := context.WithCancel(context.Background())
	if j.timeout > 0 {
		jobCtx, cancel = context.WithTimeout(context.Background(), j.timeout)
	}
	defer cancel()
	// 调用方 ctx 已取消/超时：同步取消本任务，保证 closer 立即观察到取消状态
	if err := parent.Err(); err != nil {
		cancel()
		return j.closer(jobCtx)
	}
	// 调用方 ctx 取消作为外部中止信号同步取消当前任务
	stop := context.AfterFunc(parent, cancel)
	defer stop()

	return j.closer(jobCtx)
}

// SetDrainTimeout 设置 drain 阶段等待进行中请求完成的最长时长。
// 该旋钮独立于 per-job 超时（New 的 defaultTimeout）：>0 显式超时；
// 0 使用默认 30s；负数表示不自行限时，仅由 Drain 收到的 ctx 结束等待。
func (m *Manager) SetDrainTimeout(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drainTimeout = d
}

// Drain 等待所有进行中的请求完成。
// 应在停止接受新请求之后、关闭资源之前调用。
// 使用 Acquire/Release 管理请求生命周期时，Drain 会等待所有已 Acquire 的请求 Release。
//
// 信号驱动的 Listen 流程**已经自带**这一步（Listen → stopAccepting →
// Drain → Shutdown），无需手工再调；只有自己编排关闭流程（如自己接管
// signal.Notify）时才需要显式调用本方法。
func (m *Manager) Drain(ctx context.Context) {
	// core#191：nil ctx = Background（#159 全仓口径，单源收敛到
	// pkg/contextx.OrBackground）。
	ctx = contextx.OrBackground(ctx)
	m.waitForRequests(ctx)
}

// waitForRequests 等待进行中的请求完成。
func (m *Manager) waitForRequests(ctx context.Context) {
	m.mu.Lock()
	drainTimeout := m.drainTimeout
	m.mu.Unlock()

	var deadline time.Time
	switch {
	case drainTimeout > 0:
		deadline = time.Now().Add(drainTimeout)
	case drainTimeout == 0:
		deadline = time.Now().Add(defaultDrainTimeout)
	default: // 负数：不自行限时，仅受 ctx 控制
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		refCount := m.refCount.Load()
		if refCount <= 0 {
			m.safeLog(slog.LevelInfo, "all requests completed")
			return
		}

		if !deadline.IsZero() && time.Now().After(deadline) {
			m.safeLog(slog.LevelWarn, "timeout waiting for requests", "pending", refCount)
			return
		}

		select {
		case <-ctx.Done():
			m.safeLog(slog.LevelWarn, "context cancelled, requests still pending", "pending", refCount)
			return
		case <-ticker.C:
			// 继续等待
		}
	}
}

// Errors 返回 Shutdown 过程中收集的错误：teardown 失败（含 panic）、
// closer job 失败（返回 error 或 panic）、被 Listen 第二枪跳过的剩余任务
// （"skipped, shutdown aborted by signal"，core#142）以及**日志出口 panic**
// 的合成错误（"log sink panicked while logging ..."，F2：关停不因打日志
// 失败而中断，但故障必须可观测），按发生顺序排列。
// 不会触发 Shutdown；如需触发请显式调用 Shutdown。
// 返回的是副本，调用方修改不影响内部状态。
func (m *Manager) Errors() []error {
	m.errMu.Lock()
	defer m.errMu.Unlock()
	errs := make([]error, len(m.shutdownErrs))
	copy(errs, m.shutdownErrs)
	return errs
}
