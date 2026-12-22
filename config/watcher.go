package config

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	"github.com/oekit/core/internal/logkey"
	"github.com/oekit/pkg/contextx"
	pkgerrors "github.com/oekit/pkg/errors"
)

// ConfigSource 是配置源接口。
type ConfigSource interface {
	// Read 读取配置内容。
	Read() ([]byte, error)

	// Watch 启动配置监听，变化时调用 onChange。
	//
	// 契约（core#144 钉死，同包 OverlaySource.Watch 依赖同一口径）：
	//   - **非阻塞**：启动监听后即返回，监听在实现自起的 goroutine 内进行——
	//     阻塞式实现会让 ConfigWatcher.Start 在同步调用本方法时永不返回；
	//   - ctx 取消时停止监听，自起的 goroutine 退出；
	//   - onChange 由实现自起的 goroutine 调用（可能滞后于源的实际变化），
	//     实现负责对回调 panic 自行收编（OverlaySource 是参考实现）。
	Watch(ctx context.Context, onChange func())
}

// ConfigWatcher 是配置热更新监听器。
// 支持监听配置文件变化并自动重载。
type ConfigWatcher[T any] struct {
	current  atomic.Pointer[T]
	source   ConfigSource
	parser   func([]byte) (*T, error)
	onChange func(old, new *T)
	mu       sync.Mutex
	// dispatchMu 串行化 Reload 的 Swap+回调**入队**：并发 Reload（手动触发与
	// Watch 回调同时到）曾可能乱序投递，消费方把旧配置当最新应用。
	// Read+parse 仍在此锁之外（慢读不阻塞别的重载），读取次序由 readSeq
	// 代号裁决——见 Reload。**用户回调不在此锁内执行**（core#137：回调
	// 队列化到独立 dispatch goroutine，锁内只做 Swap 与入队两件快事）。
	dispatchMu sync.Mutex
	// readSeq 给每次 Read 完成的读取发一个单调递增的代号。解析完成后
	// Swap 前比对代号：落后于已应用代号的迟到结果直接丢弃——先发起的
	// 重载若解析慢，会在后发起的重载之后完成 Swap，把旧值盖回去（core#81
	// 实测：旧配置赢了，而源已是新内容）。代号取在 Read 返回时刻而非
	// 发起时刻：谁读到的源内容更新，谁才应该赢。
	readSeq    atomic.Int64
	appliedSeq int64 // dispatchMu 保护：已应用的最大代号
	loggerV    atomic.Pointer[slog.Logger]

	// startMu 串行化 Start（F11 ③ 幂等）：started 置位后重复 Start 不再
	// 调 ConfigSource.Watch（双订阅会让同一变更触发两次重载），直接返回
	// 首次结果（成功 nil / 失败时同一错误）。运行期 Reload 不取此锁。
	startMu  sync.Mutex
	started  bool
	startErr error

	// 回调投递队列（core#137）：入队在 dispatchMu 内（入队序 = Swap 序 ⇒
	// 投递保序），执行在单独的 dispatch goroutine（pendingOnce 惰性启动，
	// 与 watcher 同生命周期）——用户回调永不持锁执行：
	//   - onChange 内再调 Reload（同 goroutine 重入）不再死锁——Reload 的
	//     锁都归得回来，回调只是再入队；
	//   - onChange 同步等待另一 goroutine 的 Reload 完成，同样不再死锁；
	//   - 慢回调不再卡住 Watch 通道的后续重载投递（只排队，不阻塞 Swap）。
	pendingMu   sync.Mutex
	pendingCond *sync.Cond
	pending     []pendingChange[T]
	pendingOnce sync.Once
	// dispatchRunning 在 dispatchLoop 启动瞬间置位（懒启动的观测点，测试用）。
	dispatchRunning atomic.Bool

	// ---- 关停与背压（core#312） ----
	//
	// cancelWatch 是 Start 时派生给 ConfigSource.Watch 的可取消 ctx 的
	// cancel 函数：Close 据此**取消订阅**（ConfigSource 契约：ctx 取消时
	// 停止监听）。此前 watcher 无 Close 语义，订阅只能靠调用方自己取消 ctx，
	// 且 dispatchLoop 永不退出——关停后到达的配置变更仍会跑 Reload →
	// onChange → 消费方拿**已关闭的资源**做重建（core#312）。
	cancelWatch context.CancelFunc
	// lifeMu 串行化生命周期字段迁移（cancelWatch / Start 与 Close 的
	// closed 检查）：Start 在锁内检查 closed 并登记 cancelWatch，Close 在同一
	// 把锁内置位 closed 并取走 cancelWatch——此前 cancelWatch 无保护，并发
	// Start/Close 既会数据竞争，Close 也可能错过刚建立的订阅（core#deep-1223）。
	lifeMu sync.Mutex
	// closed 在 Close 后置位：watch 回调与 Reload 据此拒绝再入队（关停后
	// 不再投递）。
	closed atomic.Bool
	// closeOnce 保证 Close 幂等（AGENTS.md「组件 Close 统一 Close(ctx) error
	// + sync.Once 幂等」）。
	closeOnce sync.Once
	// maxPending 是回调投递队列的长度上限（背压，core#312）。超出时**合并
	// 队尾两条**而非无限增长（链式完整性保持：被合并的两条变成
	// (old_i, new_{i+1})，消费方看到的仍是合法的 old→new 序列，最终配置
	// 一定送达）并记 WARN 留痕。
	maxPending int
	// coalescedCount 累计被合并掉的事件数（可观测面）。
	coalescedCount atomic.Int64
	// droppedCount 累计因超过上限而被合并掉的事件数（与 coalescedCount 同
	// 口径，单独计数便于告警阈值判定）。
	droppedCount atomic.Int64
}

// defaultMaxPending 是回调投递队列的默认长度上限（core#312）。
//
// 取 256：正常运维连更（人工改配置、保存即生效）远低于此量级；而「慢回调
// （回调里重建下游连接池、热更大配置，秒级）× 高频源」这一组合下，无界
// 队列会让内存按事件数线性涨——上限把最坏情况钉在「256 份配置快照」。
const defaultMaxPending = 256

// pendingChange 是一次待投递的回调：fn 在**入队时**捕获——OnChange 换了
// 新回调后，旧回调不会收到它注册之后才入队的事件之外的事件（投递时再读
// w.onChange 会让新回调收到注册前的旧事件，语义反而更差）。
type pendingChange[T any] struct {
	fn      func(old, new *T)
	old, nw *T
}

// logger 返回当前 logger(atomic 加载)。
func (w *ConfigWatcher[T]) logger() *slog.Logger { return w.loggerV.Load() }

// NewConfigWatcher 创建配置监听器。
//
// 参数:
//   - source: 配置源（如文件、Nacos——见 nacos.NewConfigSource）
//   - parser: 配置解析函数（如 YAML 解析）
func NewConfigWatcher[T any](source ConfigSource, parser func([]byte) (*T, error)) *ConfigWatcher[T] {
	w := &ConfigWatcher[T]{
		source:     source,
		parser:     parser,
		maxPending: defaultMaxPending,
	}
	w.pendingCond = sync.NewCond(&w.pendingMu)
	w.loggerV.Store(slog.Default().With("component", "config-watcher"))
	return w
}

// SetMaxPending 设置回调投递队列的长度上限（core#312，背压）。
//
// n <= 0：恢复默认（defaultMaxPending）。队列超出上限时**合并队尾两条**
// （保持链式完整性：被合并的两条变成 (old_i, new_{i+1})，消费方看到的仍是
// 合法的 old→new 序列，最终配置一定送达）并记 WARN 留痕——不是静默丢弃。
//
// 缺省上限 256 已足够覆盖正常运维连更；调用方极少需要调整，本方法存在的
// 意义是让「回调极慢 + 源极高频」的宿主能把内存上限压得更低。
func (w *ConfigWatcher[T]) SetMaxPending(n int) {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	if n <= 0 {
		n = defaultMaxPending
	}
	w.maxPending = n
}

// CoalescedCount 返回累计被合并掉的事件数（core#312，可观测面）。
//
// 正常负载下恒为 0；持续非零 ⇒ 回调跟不上配置变更速率（慢回调 × 高频源），
// 应当排查消费方。
func (w *ConfigWatcher[T]) CoalescedCount() int64 {
	return w.coalescedCount.Load()
}

// Close 关闭 watcher：取消源订阅 + 停止 dispatchLoop + 排空 pending
// （core#312）。
//
// 此前 watcher **无 Close 语义**（godoc 曾自认「与既有行为一致」）：订阅
// 只能靠调用方自己取消 ctx，dispatchLoop 永不退出。⇒ 关停序列里资源
// （DB 连接、客户端）已在 PhaseClose 关闭，此后到达的配置变更仍会跑
// Reload → onChange → 消费方拿**已关闭的资源**做重建，错误只被隔离成
// 日志，关停日志里出现一批「onChange panicked」噪音，运维还要分辨
// 「关停噪音」与「真故障」。
//
// Close 后：
//   - 源订阅被取消（不再收到变更回调）；
//   - dispatchLoop 退出（不再投递任何回调）；
//   - pending 被排空丢弃（关停期内的配置变更不再惊动消费方）；
//   - 后续的 Reload 调用返回错误（不再 Swap、不再入队）。
//
// 幂等（sync.Once）：重复 Close 只生效一次，返回 nil。
//
// ctx 参数：用于**排空 pending**时的等待上界——Close 本身不做 IO，
// ctx 取消不影响其语义（排空是丢弃，不是等待完成）。
func (w *ConfigWatcher[T]) Close(ctx context.Context) error {
	w.closeOnce.Do(func() {
		// 生命周期字段在 lifeMu 内迁移：与 Start 的「检查 closed + 登记
		// cancelWatch」互斥——Close 不会错过刚建立的订阅，cancelWatch 的
		// 读写也不再竞争（core#deep-1223）。
		w.lifeMu.Lock()
		w.closed.Store(true)
		cancelWatch := w.cancelWatch
		w.cancelWatch = nil
		w.lifeMu.Unlock()
		// 取消源订阅：ConfigSource 契约「ctx 取消时停止监听」。
		if cancelWatch != nil {
			cancelWatch()
		}
		// 与 Reload 的 Swap+入队串行（锁序 dispatchMu → pendingMu，与
		// Reload 一致）：置位 closed 后等正在进行的 Reload 收尾，再清空
		// pending 并广播——Close 返回后不会再有任何已放行的 Reload 把新配置
		// Swap 进来；广播在 pendingMu 内唤醒可能正阻塞在 pendingCond.Wait 上
		// 的 dispatch goroutine，让它看到 closed 并退出（core#deep-1223）。
		w.dispatchMu.Lock()
		w.pendingMu.Lock()
		w.pending = nil
		w.pendingCond.Broadcast()
		w.pendingMu.Unlock()
		w.dispatchMu.Unlock()
	})
	return nil
}

// SetLogger 设置自定义日志记录器。
// 任意时刻可调:logger 经 atomic.Pointer 保护(2026-09-06 复审修复,
// 原实现无锁写,Start 后 Watch 回调 goroutine 并发读构成数据竞争)。
func (w *ConfigWatcher[T]) SetLogger(l *slog.Logger) {
	if l != nil {
		w.loggerV.Store(l)
	}
}

// Get 获取当前配置。
func (w *ConfigWatcher[T]) Get() *T {
	return w.current.Load()
}

// Start 启动配置监听：**先订阅后读首快照**（F11 ④），随后监听配置变化。
//
// 初始加载**不触发 OnChange 回调**（core#138 钉死契约）：回调只在第二次
// 及以后的重载投递（且 old/new 两值齐备——首载没有 old 可交）。要拿到
// 初始配置，在 Start 返回后直接 Get()；组合 config.Snapshot 时请手动
// 补一次首载发布（见 Snapshot 包文档「与 ConfigWatcher 的分工」示例）。
//
// # 变更可见性契约（F11 ④）
//
//   - **注册（Watch 返回）之后的变更不丢**：订阅先于首读建立，注册后到达的
//     变更一定会触发重载；
//   - **注册之前的变更由首读快照覆盖**：Start 返回时 Get() 是首读那一刻的
//     源内容（源接口没有「原子读+订阅」时，这是能做到的最强保证）；
//   - 首读与订阅之间到达的变更由 Watch 回调兜住，但回调**门控到首载完成
//     之后**才执行（见下），因此回调读到的必然不早于首快照——不会出现
//     「回调先应用新值、首读的旧快照随后按 readSeq 把新值反盖回去」的丢
//     变更交错。这是 configSource 接口无法原子订阅时在 watcher 层能闭合的
//     窗口；真正原子的「读当前值+注册」需要源实现提供（接口演进方向）。
//
// 订阅委托 ConfigSource.Watch 的**非阻塞**契约（见 ConfigSource 接口文档，
// core#144）：Watch 在自起 goroutine 内监听、立即返回，本方法因此同步返回
// ——不会等待任何监听结束。
//
// # 幂等（F11 ③）
//
// 重复调用不重复订阅：started 置位后直接返回首次结果（成功 nil；失败时
// 同一错误）。首启失败也会留下已建立的订阅（Watch 无注销口，只能靠 ctx
// 取消），失败后由源变更触发的重试重载仍可能把配置补上——但 Start 的返回
// 值保持首次判定，不因后续重试而变。
//
// nil ctx 按 Background 处理（core#159 的 OrBackground 全仓口径，
// F11 ①）——真实 source 在 Watch 里读 ctx.Done 决定生命周期，nil 会直接
// 解引用 panic。
//
// # ctx 应派生自应用根 ctx（core#312）
//
// ctx 取消会停止**源监听**，但**不会**停止 dispatch goroutine、也不会排空
// 已入队的回调 ⇒ 只靠 ctx 取消的 watcher 在关停后仍可能向消费方投递回调
// （消费方资源此时可能已关闭）。
//
// ⇒ 推荐把 ctx 派生自应用根 ctx（bootstrap 的 app.Context()），并在关停
// 序列里调用 Close(ctx) 收口：Close 取消订阅、停 dispatchLoop、排空 pending。
// 两道闸（ctx + Close）各自负责一半，缺一不可。
func (w *ConfigWatcher[T]) Start(ctx context.Context) error {
	ctx = contextx.OrBackground(ctx)

	w.startMu.Lock()
	defer w.startMu.Unlock()
	if w.started {
		return w.startErr
	}

	// 先订阅：Watch 返回后到达的变更必有回调。回调在首载完成前阻塞
	// （ready 门控），保证「回调读到的内容不早于首快照应用」。
	ready := make(chan struct{})

	// 「检查 closed + 登记取消函数」在 lifeMu 内与 Close 互斥
	// （core#deep-1223）：已关闭的 watcher 拒绝 Start，不再建立源订阅；
	// 并发 Close 要么先置 closed 导致本次 Start 被拒，要么拿到刚登记的
	// cancelWatch 取消订阅——不存在关闭后仍活着的新订阅。
	w.lifeMu.Lock()
	if w.closed.Load() {
		w.lifeMu.Unlock()
		return pkgerrors.New("config watcher: closed; start rejected")
	}
	// 订阅用**派生 ctx**（core#312）：Close 需要能取消订阅，而调用方传的
	// ctx 归调用方所有（生命周期不由 watcher 决定）。派生 ctx 的 cancel
	// 存进 cancelWatch，Close 时调用 ⇒ 源停止监听。该 ctx 同时是订阅的
	// 生命周期 ctx：Close 或调用方 ctx 取消都会统一终止（回调门控也监听它）。
	watchCtx, cancelWatch := context.WithCancel(ctx) //nolint:gosec // G118 误报：cancel 存入 w.cancelWatch，由 Close 的 closeOnce 调用（见 Close 的 cancelWatch 调用点）
	w.cancelWatch = cancelWatch
	w.lifeMu.Unlock()

	w.started = true
	w.source.Watch(watchCtx, func() {
		// 首载完成（ready 关闭）或生命周期 ctx 取消（Close / 调用方 ctx）
		// 任一发生即离开门控：Close 后不再等待首载，也不触发重载。
		select {
		case <-ready:
		case <-watchCtx.Done():
			return
		}
		// 关停后不再触发重载（core#312）：Close 之后到达的变更不得再惊动
		// 消费方（此刻消费方的资源可能已关闭）。
		if w.closed.Load() {
			return
		}
		if err := w.Reload(); err != nil {
			w.logger().Error("config reload failed", logkey.Err, err)
		}
	})

	// 再读首快照。
	err := w.Reload()
	close(ready)
	w.startErr = err
	return err
}

// OnChange 注册配置变更回调。
//
// **首载不回调**（core#138 钉死契约）：Start 的初始加载与 Reload 首次
// 应用（此前 Get 返回 nil）都不会触发回调——回调只在第二次及以后的
// 重载投递，old/new 两值齐备。这是有意行为（watcher_test 有测试钉住）：
// 首载交不出有意义的 old 值，回调里「diff 新旧」的常见写法会被 nil 打穿。
// 要处理初始配置，请在 Start 返回后直接读 Get()。
//
// 回调在**独立的 dispatch goroutine 上串行执行**（core#137 队列化投递）：
// 同一 watcher 的回调按重载应用的次序（Swap 序）逐个投递，永不并发、永不
// 持 watcher 内部锁执行——回调里再调 Reload（含经别的 goroutine 间接等待
// Reload 完成）不会死锁；慢回调不阻塞后续重载的 Swap（Get 立即可见新值，
// 回调随后送达）。回调自身 panic 被隔离为 ERROR 日志，dispatch 循环存续
// （历史行为是 panic 直接打死调用方 goroutine 所在的进程面）。隔离是
// **无条件的**（core#157）：收编出口自身防 panic——宿主 logger（SetLogger
// 注入）在记录这条日志时再 panic 也只降级 stderr 留痕，循环照样存续。
//
// 首次有回调可投递时才启动 dispatch goroutine；它与 watcher 同生命周期
// ——**Close 后该 goroutine 退出**（core#312：此前 watcher 无 Close 语义、
// dispatchLoop 永不退出，关停后仍会投递回调）。
//
// # 生命周期与背压（core#312）
//
//   - **Close**：取消源订阅 + 停 dispatchLoop + 排空 pending。Close 之后
//     到达的配置变更不再触发回调（消费方资源可能已关闭）；重复 Close 幂等。
//   - **Start 的 ctx**：推荐派生自**应用根 ctx**（如 bootstrap 的
//     app.Context()），使 watcher 的生命周期与应用生命周期对齐。ctx 取消
//     仍会停止源监听，但**不会**停止 dispatchLoop——那由 Close 负责。
//   - **背压**：投递队列有上限（默认 256，见 SetMaxPending）。超出时合并
//     队尾两条并记 WARN（最终配置一定送达，链式完整性保持）。
func (w *ConfigWatcher[T]) OnChange(fn func(old, new *T)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onChange = fn
}

// Reload 手动触发配置重载。
// 读取次序按 Read 完成时刻的代号裁决——代号落后的迟到结果（解析慢的重载）
// 被丢弃，**最新读到的配置**最终胜出，不会出现「先发起的重载后完成 Swap，
// 把新配置盖回旧值」（core#81）。
//
// 返回时 Swap 已完成（Get 可见新值）；onChange 回调经队列在独立 dispatch
// goroutine 上随后按序投递（core#137）——回调不再在 Reload 的调用栈上同步
// 执行，也不在 watcher 内部锁内执行。
func (w *ConfigWatcher[T]) Reload() error {
	// 关停后拒绝重载（core#312）：Close 之后不得再 Swap 新配置、不得再
	// 入队投递（此刻消费方的资源可能已关闭）。
	if w.closed.Load() {
		return pkgerrors.New("config watcher: closed; reload rejected")
	}
	data, err := w.source.Read()
	if err != nil {
		return err
	}

	// 代号取在 Read 返回时刻：Read 交出的内容反映源在该时刻的状态，
	// 谁的 Read 更晚完成，谁的内容就更新——它才应该在竞态中胜出
	// （按发起时刻发号会把「读得早但解析慢」的一方误判为新）。
	seq := w.readSeq.Add(1)

	newCfg, err := w.parser(data)
	if err != nil {
		return err
	}
	if newCfg == nil {
		// F11 ②：parser 返回 (nil, nil) 是**坏配置**而不是「空配置」——
		// 发布 nil 会让 Get() 的消费方 nil 解引用，Start 却报成功。与
		// OverlaySource/governance 的 fail-closed 口径对齐：拒载。
		return pkgerrors.New("config watcher: parser returned nil config without error; refusing to publish (fail-closed)")
	}

	w.dispatchMu.Lock()

	// Swap 前复核 closed（core#deep-1223）：Close 在同一把 dispatchMu 上
	// 清空 pending 后才返回，因此锁内看到 closed=true 就拒绝携带新配置
	// ——Close 之后不会再有 Swap / 入队；这条也覆盖「Reload 读/解析期间
	// Close 已返回」的窗口（入口那次检查只是快路径，挡不住该窗口）。
	if w.closed.Load() {
		w.dispatchMu.Unlock()
		return pkgerrors.New("config watcher: closed; reload rejected")
	}

	// 代次校验：解析期间已有更新（代号更大）的重载应用过 ⇒ 本次读到的是
	// 旧内容，Swap 只会把旧值盖到新值之上。丢弃（返回 nil——重载这件事
	// 已经由代号更新的那次完成，迟到方没有可报告的失败）。
	if seq < w.appliedSeq {
		w.dispatchMu.Unlock()
		return nil
	}
	w.appliedSeq = seq

	oldCfg := w.current.Swap(newCfg)

	// 回调入队（仍在 dispatchMu 内 ⇒ 入队序 = Swap 序 ⇒ 投递保序），
	// 执行在 dispatch goroutine 上（锁外）——core#137。
	var fn func(old, new *T)
	coalesced := 0
	maxPending := 0
	w.mu.Lock()
	fn = w.onChange
	w.mu.Unlock()
	if fn != nil && oldCfg != nil {
		w.pendingMu.Lock()
		if w.closed.Load() {
			// 关停后不再投递（core#312）：pending 一律丢弃。Close 在置位
			// closed 后等待 dispatchMu，这里放行的 Reload 只在 close 返回前
			// 完成 Swap，事件本身丢弃（core#deep-1223）。
			w.pendingMu.Unlock()
			w.dispatchMu.Unlock()
			return nil
		}
		w.pending = append(w.pending, pendingChange[T]{fn: fn, old: oldCfg, nw: newCfg})
		// 背压（core#312）：队列超出上限时**合并队尾两条**而非无限增长。
		//
		// 为什么合并而不是丢中间那条：合并保持**链式完整性**——被合并的两条
		// (old_i, new_i) 与 (old_{i+1}, new_{i+1}) 变成 (old_i, new_{i+1})，
		// 消费方看到的仍是合法的 old→new 序列（每条的 old 恰是上一条的
		// new），最终配置一定送达；而丢中间那条会留下一个「old 与上一条的
		// new 不连续」的序列，消费方按 old/new 做 diff 时会算出一次虚假的
		// 大跨度变更。
		//
		// 为什么必须有上界：慢回调（回调里重建下游连接池、热更大配置，秒级）
		// + 高频源（运维连续保存、多子源 OverlaySource 扇入叠加）时，入队
		// 速率可持续高于投递速率 ⇒ 无界队列 + 每条两份 *T 快照 ⇒ 进程内存
		// 按事件数线性涨，且**无任何告警点**（core#312）。
		//
		// maxPending 必须在锁内取局部快照（core#deep-1223）：SetMaxPending
		// 并发写 w.maxPending 时，解锁后的日志读字段是数据竞争。
		maxPending = w.maxPending
		if len(w.pending) > maxPending {
			n := len(w.pending)
			w.pending[n-2].nw = w.pending[n-1].nw
			w.pending = w.pending[:n-1]
			w.coalescedCount.Add(1)
			w.droppedCount.Add(1)
			coalesced = n
		}
		w.pendingMu.Unlock()
		if coalesced > 0 {
			w.logger().Warn("config onChange queue coalesced (backpressure)",
				"queue_len", coalesced-1,
				"max_pending", maxPending,
				"coalesced_total", w.coalescedCount.Load(),
			)
		}
		w.pendingCond.Signal()
		w.pendingOnce.Do(func() { go w.dispatchLoop() })
	}

	w.dispatchMu.Unlock()
	return nil
}

// dispatchLoop 是回调投递的专职 goroutine：从队列逐条取出（FIFO），
// 在**不持有任何 watcher 锁**的状态下执行用户回调；回调 panic 就地收编
// 为 ERROR 日志（pkg/errors.Recovered，core#136 同一单源），循环存续——
// 一次回调失控不能永久哑掉后续所有配置变更通知。
func (w *ConfigWatcher[T]) dispatchLoop() {
	w.dispatchRunning.Store(true)
	for {
		w.pendingMu.Lock()
		for len(w.pending) == 0 {
			// 关停后退出 dispatchLoop（core#312）：此前它永不退出，关停后
			// 仍会投递回调（消费方资源可能已关闭）。Close 会置位 closed 并
			// Broadcast 唤醒本 goroutine。
			if w.closed.Load() {
				w.pendingMu.Unlock()
				return
			}
			w.pendingCond.Wait()
		}
		if w.closed.Load() {
			// Close 之后到达的队列：排空丢弃，不再投递。
			w.pending = nil
			w.pendingMu.Unlock()
			return
		}
		item := w.pending[0]
		w.pending = w.pending[1:]
		w.pendingMu.Unlock()

		w.deliver(item)
	}
}

// logRecovered 在 panic 收编出口内安全留痕（core#157 单源：deliver 与
// OverlaySource.Watch 的收编出口共用这一份防御，「收编出口再 panic 会打死
// goroutine」的论证只留这一份，chain.RunReporter 同款论证的镜像）。
//
// 为什么必须有兜底：收编出口运行在**已消费过 recover 的 defer 闭包内**——
// 留痕调用（宿主注入的 logger / slog.Default：第三方日志 SDK 内部错误、
// 并发 map 写、序列化故障都可能 panic）在出口内再 panic 时，同一 goroutine
// 上已无任何 recover 可接 ⇒ goroutine 整体 abort（进程级退出）。「回调
// panic 被隔离、循环存续」的承诺隐含了「logger 不 panic」这一未声明前提。
//
// 兜底再降级：logger 挂了说明日志管线本身故障，此时连 slog.Default 都可能
// 是同一个坏 handler——os.Stderr 写入不能 panic（失败仅忽略），是最后的
// 留痕通道。不留痕的兜底等于把故障藏两次，运维现场至少要剩一条事故痕迹。
func logRecovered(fallback string, log func()) {
	defer func() {
		if pkgerrors.Recovered(recover()) != nil {
			_, _ = fmt.Fprintf(os.Stderr, "%s\n", fallback)
		}
	}()
	log()
}

// deliver 执行单条回调，panic 收编为日志。
//
// 收编出口自身防 panic（core#157，logRecovered 单源）：宿主注入的 logger
// 在这条恢复路径上再 panic 只降级 stderr，dispatch goroutine 不死——
// OnChange 的「dispatch 循环存续」承诺不再隐含「logger 不 panic」前提。
func (w *ConfigWatcher[T]) deliver(item pendingChange[T]) {
	defer func() {
		perr := pkgerrors.Recovered(recover())
		if perr == nil {
			return
		}
		stack := ""
		var pe *pkgerrors.PanicError
		if errors.As(perr, &pe) {
			stack = string(pe.Stack)
		}
		logRecovered(
			fmt.Sprintf("config: onChange panicked (dispatch loop survived, logger panicked while reporting): %v\n%s",
				perr, stack),
			func() {
				w.logger().Error("config onChange panicked (isolated by dispatch loop)",
					logkey.Err, perr.Error(), "stack", stack)
			},
		)
	}()
	item.fn(item.old, item.nw)
}
