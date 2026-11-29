package lifecycle

// Phase 表示关停任务的执行阶段，数值序即执行序（小者先执行）。
//
// Manager 的关停流从「单一 FIFO 队列」升级为「阶段有序」：任务按所属阶段
// 的数值序分窗执行，同阶段内按注册序（例外：PhaseClose 按注册逆序，见其
// 文档）。经 Add 注册的任务恒落 PhaseDefault；需要把任务放进明确窗口时用
// AddInPhase。
//
// 典型阶段编排（与 bootstrap.App 的关停编排一一对应）：
//
//	PhaseDefault   普通任务（Add 直落；先于一切阶段任务，按注册序）
//	PhasePreClose  资源关闭前的钩子（flush/WAL 摘要类，依赖资源仍在位）
//	PhaseClose     资源关闭（注册逆序：后注册的资源先释放）
//	PhaseWait      后台任务/goroutine 排空
//	PhaseFinal     收尾（全部资源关闭与排空之后的最后一步）
//
// 仅应使用本文件定义的常量；未定义的 Phase 值虽按数值参与排序，但属未约定
// 行为，不得依赖（未来常量表扩充可能改变相邻关系）。
type Phase int

const (
	// PhaseDefault 是 Add 的默认落点：与其它 PhaseDefault 任务一起按注册
	// 顺序执行，且先于一切显式阶段任务。不关心阶段编排的调用方（今天的
	// 绝大多数 Add 用户）行为逐字不变。
	PhaseDefault Phase = iota

	// PhasePreClose 是「资源关闭之前」的钩子窗：drain 之后、PhaseClose
	// 之前执行——flush 指标/写 WAL 摘要/释放许可证类逻辑的依赖资源此刻
	// 仍在位。按注册顺序执行。
	PhasePreClose

	// PhaseClose 是资源关闭窗，**按注册逆序执行**（后注册的资源先释放）：
	// 资源间存在依赖方向（后建的资源依赖先建的），释放必须反向进行——
	// 与 defer 的 LIFO、go-kratos Stop 的逆序停止同一惯例。需要 FIFO 的
	// 清理逻辑不要落本阶段（用 PhasePreClose 或 PhaseWait）。
	PhaseClose

	// PhaseWait 是后台任务排空窗：资源关闭之后等待后台 goroutine/worker
	// 退出。按注册顺序执行。
	PhaseWait

	// PhaseFinal 是关停收尾窗：全部资源关闭与后台排空之后执行的最后一步
	// （tracing exporter 最终 flush、nns 客户端断连类）。按注册顺序执行。
	PhaseFinal
)

// reverse 报告该阶段是否按注册逆序消费（PhaseClose 专属）：资源释放惯例
// 是后注册先释放，管理器在同阶段内择取注册序最大的任务执行。
func (p Phase) reverse() bool { return p == PhaseClose }
