# API 兼容口径

> **口径单源**：三档分级、breaking 定义、`since` 复算公式、嵌套模块边界与 `symbols` `remove` 纪律统一见 [`oekit/matrix-tools/docs/api-lifecycle-guide.md`](https://github.com/oekit/matrix-tools/blob/main/docs/api-lifecycle-guide.md)。

本仓按 oekit 的 api-lifecycle 治理清单管理导出面稳定性：`api-lifecycle.yaml`
是声明面，各包 package doc 的 `// 生命周期: <级别>` 标记是可执行面，
`matrix-tools/scripts/api_lifecycle_gate.py` 在 CI 双向核对「清单 ↔ 包注释
标记 ↔ 生产包集合」三处一致（新增包未登记 / level 与标记不一致 / 标记缺失或
重复 ⇒ 红）。根模块与嵌套模块 `transport/hertzbridge` **各自一份清单、各自
一次门禁调用**。

## 三档定义

- **Experimental**：可随时改、删、拆，不承诺任何兼容；升级风险自负。适用于
  `internal/` 内部件与消费方为零或接口仍在演进的包。
- **Stable**：同一 minor 线内只允许 additive（新增导出符号、新增方法且给零值
  默认实现、新增错误值）；跨 minor 需要破坏性变更时，先走降级流程（降为
  Experimental + 公告）再改。breaking = 改已有导出符号的签名 / 改可观测语义 /
  改默认值 / 删导出符号；修 bug（行为向文档已声明的语义收敛）不算 breaking。
- **Deprecated**：本身仍按 Stable 兼容，但必须给替代符号与迁移路径；删除只
  发生在 minor 版本边界，且 CHANGELOG 必须带 BREAKING 段。本波无 Deprecated
  包，也无已标 `// Deprecated:` 的导出符号。

## 本仓承诺

| 包 | 级别 | since | 一句话 |
|---|---|---|---|
| `chain` | Stable | v0.24.0 | 框架无关中间件链（Handler/Middleware/Chain/Recovery/Timeout） |
| `config` | Stable | v0.16.0 | YAML 加载 + struct tag 增强 + Overlay 合并 + Snapshot 热更 |
| `governance` | Stable | v0.1.0 | kitex/hertz 共用治理 schema（Parse/Store/Lookup） |
| `lifecycle` | Stable | v0.24.0 | App 契约 + Manager 优雅关停 + ReadyProbe |
| `network` | Stable | v0.24.0 | IP 工具（GetPodIP/GetLocalIP/ServerIP/IsPublicIP） |
| `transport` | Stable | v0.7.0 | 协议无关传输上下文（Transporter/Header/MapHeader） |
| `version` | Stable | v0.1.0 | ldflags 版本注入与 Metadata 查询 |
| `internal/logkey` | Experimental | v0.15.1 | 仓内日志错误字段键名单源（Go internal 挡住外部引用） |
| `workflow` | Experimental | v0.26.0 | 组合式流程编排（Pipe/Parallel/Async/Switch + Hook AOP），自 oekit/workflow 并回 |
| `transport/hertzbridge`（嵌套模块） | Stable | v0.1.1 | hertz → transport.Header/Transporter 适配单源 |

Stable 承诺覆盖：导出符号的存在性、签名、文档化的可观测语义。不覆盖：未导出
符号、内部实现、日志/错误文案的逐字措辞（除非 godoc 明确将其声明为契约）。

`since` 的口径：**承诺起点 = 该包当前级别承诺自哪一版起生效**——取
**最后一次 breaking 的下一发布版**（根模块按顶层 `vX.Y.Z`，hertzbridge 按
自己的 `transport/hertzbridge/vX.Y.Z` 线）。

为什么不是「包文件最早出现的已发布 tag」：那个值是**首发布版本**（历史锚点），
不是**承诺起点**。把两者混为一谈会把「已被 breaking 打断过的版本」划进当前
级别的自宣承诺窗口——消费方据此以为 v0.15.0 那次 breaking 仍受 Stable 承诺
保护，实际早已不保护。⇒ `config` 的 since 是 v0.16.0（v0.15.0 breaking 的
下一发布版），不是首发布版 v0.4.0。

复算方法（找出该包**最后一次 breaking** 的发布版，取其下一发布版）：

```sh
# 1) 该包历史 breaking 的发布版（查 CHANGELOG 的 Breaking 段 / 版本节）
grep -n -i 'breaking' CHANGELOG.md
# 2) 取该 breaking 版本的下一发布版 —— 即承诺起点
git tag --sort=v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | tail -1
```

首发布版本（历史锚点，**不是**承诺起点）另算，供对照：

```sh
sha=$(git log --diff-filter=A --format=%H -- <包目录> | tail -1)
git tag --contains "$sha" --sort=v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -1
```

机制落地于本波（v0.22.0 之后的 PR）：此前没有包级承诺，`since` 只作历史锚点，
不追溯判定机制落地前的变更；机制落地后的 breaking 按上表级别判定。

## 分级依据（可复算）

消费方口径：oekit 工作区内除 core 自身外的全部仓，逐仓扫 HEAD 源码里
`github.com/oekit/core/<子包>` 的 import；计数单位是「消费方仓数 + import
文件数」（含测试文件；生成物如 `oekit/matrix.go` 的字符串表不计）。

- **chain**：3 个仓 / 11 处 import（middleware 7、hertz 2、kitex 2）。自
  v0.7.0 立包，导出面未变；历史变更均为修复或 additive（v0.12.1 下游 panic
  收编、v0.14.1 Timeout(0) 显式无超时、v0.16.0 PanicError.Unwrap、v0.19.0
  迟到 panic 上报补 errors.As）。⇒ Stable。
- **config**：2 个仓 / 4 处 import（registry 2、kitex-examples 2）。历史
  breaking 均已公告迁移：v0.6.0 ConfigWatcher 日志接口改 `*slog.Logger`、
  v0.9.2 移除依赖进程环境的 env 拼写冒烟检查、v0.15.0 错误文案统一与
  isZeroValue 对齐 stdlib；v0.16.0→v0.22.0 共 7 个 minor 全部为修复或
  additive（v0.21.0 公开 API 零变化）。⇒ Stable。
- **governance**：2 个仓 / 3 处 import（hertz 2、kitex 1）。无导出签名
  BREAKING：v0.13.4 补路径前缀匹配、v0.14.1 错误链改双 `%w`、v0.19.x 新增
  泛型 LookupPathKey（additive）、v0.22.0 严格解码兑现文档已声明的拒载契约。
  ⇒ Stable。
- **lifecycle**：4 个仓 / 38 处 import（bootstrap 29、kitex 5、hertz 3、
  nns 1），本仓最大消费面之一。v0.6.0 Manager 迁入为新增类型；v0.17.0
  ReadyProbe、v0.18.0 ResourceAdderWithTimeout（可选接口，不扩 App；v0.24.0 已并入 App 并删除）、
  v0.20.0 AddInPhase 均为 additive；v0.14.1/v0.15.0 的关停语义与错误文案
  修复已完成公告。⇒ Stable。
- **network**：3 个仓 / 4 处 import（registry 2、nns 1、kitex 1）。导出签名
  自 v0.1.0 未变；v0.13.x/v0.14.2/v0.15.0/v0.22.0 均为判定语义向文档收敛的
  修复（特殊用途段补全、POD_IP 回环拒绝、pkg/urlguard 单源、ServerIP 与
  IsPublicIP 口径统一）。⇒ Stable。
- **transport**：3 个仓 / 12 处 import（middleware 5、kitex 4、hertz 3）。
  根包导出面自 v0.7.0 未变；v0.15.0 新增 hertzbridge 子包（additive，v0.19.0
  随嵌套模块拆分出根模块）、v0.16.0 MapHeader 键按 MIME 规范形式归一（对齐
  http.Header 的修复）。⇒ Stable。
- **version**：3 个仓 / 5 处 import（metrics 2、hertz 2、bootstrap 1）。自
  v0.1.0 起生产代码零变更（v0.15.1 仅测试断言去 hertz）。⇒ Stable。
- **workflow**：自 `oekit/workflow` v0.14.4 原样迁入（core#425，2027-01-02），
  API/行为逐字不变、仅 import 前缀变为 `github.com/oekit/core/workflow`；
  旧顶层模块冻结在 v0.14.4。迁移后仍未视为定型判据面 ⇒ Experimental，
  since 记首个落地版本 v0.26.0。
- **internal/logkey**：Go 可见性规则挡住外部引用，实测外部消费方 0 个；登记
  只为清单覆盖全部生产包。⇒ Experimental。
- **transport/hertzbridge**：2 个仓 / 2 处 import（hertz/transportx、
  middleware/transporter，旧同构副本已删除）。模块 tag 线 v0.1.0（拆分首发）
  → v0.1.1（修 require core 地板，消除 ambiguous import）；v0.1.1 是首个可直
  接 `go get` 的可用版，此后导出面零变更。⇒ Stable。

## 嵌套模块各自成册

`transport/hertzbridge` 自带 `go.mod`（module
`github.com/oekit/core/transport/hertzbridge`）与独立 tag 线
`transport/hertzbridge/vX.Y.Z`，是**独立模块**：根模块清单不登记它的包，它
的 `api-lifecycle.yaml` 只登记自己的根包，CI 对两个模块各跑一次门禁（判据按
各自 `go.mod` 读 module 路径）。

## 维护纪律

- 新增生产包 ⇒ 同步登记对应模块的 `api-lifecycle.yaml` + 在 package doc 加
  标记，否则 CI 的 API Lifecycle job 判红；
- 包定级变更（升/降级）⇒ 同步改清单、包注释标记与本文档；
- 退役导出符号 ⇒ 源码标 `// Deprecated:` 并在清单 `symbols:` 段登记
  since/remove/reason/replacement，到期未删即门禁红。