// Package config 提供 YAML 配置文件加载、struct tag 增强和反射合并。
//
// 所有 enjoydream 后端服务共享此包，统一配置加载方式。
//
// # 核心特性
//
//   - 泛型加载：LoadBootstrap[T] 自动反序列化到目标结构体
//   - Struct tag 增强：default/env/range/options 零值填充、环境变量注入与 fail-closed 校验
//   - 反射合并：OverlayMerge 支持嵌套结构体和指针字段的深度合并
//   - Nacos 集成：配合 nacos.LoadAndMerge 实现远程配置覆盖本地默认值
//   - 热更快照：Snapshot[T] 原子发布已解析值，Get 永不返 nil，代次单调可观测
//
// # 快速接入
//
// 定义配置结构体：
//
//	type AppConfig struct {
//	    Port    int            `yaml:"port"`
//	    Nacos   nacos.Bootstrap `yaml:"nacos"`
//	    DB      struct {
//	        DSN string `yaml:"dsn"`
//	    } `yaml:"db"`
//	}
//
// 加载配置：
//
//	cfg, err := config.LoadBootstrap[AppConfig]("dev")
//	if err != nil {
//	    log.Fatal(err)
//	}
//
// # 加载入口（按来源选）
//
//   - `LoadBootstrap[T](envFlag)`：**etc/ 约定**下的路径查找（etc/config.yaml →
//     etc/config-{env}.yaml），返回 *T；
//   - `LoadFile(path, dst)`：**任意路径**（CLI -config 传的路径、容器内固定挂载位
//     如 /app/plugins.yaml、部署方自定路径）；
//   - `Unmarshal(data, dst)`：**字节源**（API 下发、模板渲染产物、测试夹具）。
//
// 三个入口共享**同一条解码线**（展开 ${VAR} → 可选严格判定 → 解码 → tag 接线），
// 因此严格模式（WithStrict()）的诊断面（嵌套路径 + 该层合法键清单 + 近似拼写建议）
// **与来源无关**——不会因为「不是从 etc/ 约定路径读的」就退化成一条
// “field X not found in type Y”。
//
// `${VAR}` 展开是 YAML 解码前的**纯文本替换**，不感知标量上下文：值含换行
// 会被折叠为空格、含 `#` 会被当注释截断、含反斜杠（`\`）会在双引号标量里
// 被 YAML 二次解释转义（`\n` 变真换行，core#83——Windows 路径 `C:\data`、
// 正则、密钥常含 `\`，无引号/单引号标量也一并拒载，无法感知标量上下文）。
// 为避免「解析成功但值已损坏」的静默失败，上述形态与此后补齐的前导引号、
// 前导流集合指示符 `[` / `{`（core#372）一律拒载（fail-closed，错误信息带
// 变量名/形态）——多行证书、含注释符或反斜杠的 token 请改经 ApplyEnvOverlay
// （结构体级 env 注入，无文本上下文问题）传入（core#59；本清单与 expandEnv
// godoc/loader.go 的拦截分支同源，core#195 补齐第四类）。YAML 注释里的
// 占位符不参与解码，跳过替换并保留原文（core#373）。
//
// # Struct Tag 增强（default/env/range/options/require）
//
// LoadBootstrap 在 yaml unmarshal 之后依次执行 ApplyEnv → FillDefaults →
// ValidateTags（经 ApplyTagPasses，带 FieldSet）；四个函数也可单独用于任意
// 结构体指针：
//
//	type Server struct {
//	    Host    string        `default:"localhost"`
//	    Port    int           `default:"8080" env:"APP_PORT" range:"(0,65535]"`
//	    Timeout time.Duration `default:"5s" range:"(0,30s]"`
//	    Mode    string        `default:"dev" options:"dev,prod"`
//	    Secret  string        `require:"true" env:"APP_SECRET"` // 必须外部提供
//	}
//
// 优先级（写死）：yaml 显式值 > env tag（env 已设置且字段为零值时才填）>
// default tag。
//
// # 零值歧义与 FieldSet
//
// 0/""/false/空切片与"未设置"对反射不可区分。yaml 显式写 `port: 0` 时：
//
//   - LoadBootstrap / ApplyTagPasses：内部构建 FieldSet，显式零值保留，不被
//     default / env 覆盖；
//   - 单独调用 FillDefaults / ApplyEnv（不带 WithFieldSet）：保持历史行为，零值
//     会被 default 覆盖——需要区分请传 FieldSetFromYAML + WithFieldSet，或对
//     少量字段用指针类型。
//
// 整份配置都要区分零值时，全量 *T 改造成本很高：优先用 FieldSet；少量关键
// 字段用指针类型仍可行。不要在未评估成本前把配置结构体整体指针化。
//
// # require
//
// 字段必须由 yaml / env 显式提供，default 不算「提供」（FillDefaults 永不填
// require 字段）。带 FieldSet 时显式零值也算通过；ValidateTags 在缺失时报错
// 并指出应设置的 env 变量名。
//
// # env 卫生与命名检查
//
// ValidateTags 只做**静态**检查（与进程环境无关）：
//
//   - env 变量名须匹配 `[A-Za-z_][A-Za-z0-9_]*`；
//   - 同一次校验内重复的 env 名报错。
//
// 命名一致性是**可选**的：`LintEnvNaming` 返回「声明名 ≠ 推导约定名」
// （`backup_archive_format` → `BACKUP_ARCHIVE_FORMAT`）的诊断列表；需要
// fail-closed 时传 `WithEnvNamingLint()`。有意自定义名（如 `LOG_PATH`）请打
// `ignorederived:"true"` 豁免。不要依赖「环境里恰好有某变量」做拼写判定——
// 会误报 PATH/HOME 等系统变量，且漏掉无人设置的真拼写错误（core#8）。
//
// # env 命名策略（前缀 / 逐字段覆盖）
//
// 字段的 env 变量名默认由结构体作者逐字段写死（`env:"NAME"` tag）。宿主若要
// **统一前缀**（`PB_` / `APP_` / `SVC_`）或**逐字段改名**（历史 env 名与 yaml
// 键对不上、需保留兼容），用 EnvNaming——见 envnaming.go：
//
//	cfg, err := config.LoadBootstrap[MyConfig]("dev",
//	    config.WithEnvPrefix("PB_"),                    // 全局前缀
//	    config.WithEnvOverrides(map[string]string{
//	        "upload.local_import.enabled": "PB_LOCAL_IMPORT_ENABLED", // 逐字段覆盖
//	    }),
//	)
//
// 名字解析顺序：覆盖表 → env tag → 路径派生名（yaml 键路径的 SCREAMING_SNAKE）。
// 覆盖表命中即用表里的**绝对名**（值为空串 = 该字段不走 env）；前缀只加在
// 本包推导的名字上。**未启用策略时行为与历史逐字一致**：只有打了 env tag 的
// 字段读 env。
//
// 覆盖表的键是 **yaml 键路径**（与严格模式诊断路径同口径）：嵌套用 `.` 连接、
// 切片元素不编号、`yaml:",inline"` 的子字段拍平到父级。
//
// 支持类型：标量（string/int*/uint*/float*/bool）、time.Duration（time.ParseDuration
// 文法）、[]string（default/env 逗号切分）。range 仅数值字段，文法
// `[a,b]`/`(a,b)`/`[a,b)`/`(a,b]`/单端 `[a,)`/`(,b]`（Duration 字段边界用
// duration 文法如 "(0,30s]"）；options 仅 string 字段，空串也算未命中枚举
// （可选枚举请配 default）。tag 非法或值越界一律报错（fail-closed）并携带
// 字段路径（嵌套 `Server.Port`、切片 `Items[1].Qty`）。
//
// 遍历覆盖嵌套 struct、*struct（nil 按需分配）、[]struct；不遍历 map，
// 跳过非导出字段。
//
// ConfigWatcher 不自动执行这些 pass（其 parser 由调用方提供）；热更场景可在
// parser 里自行调用 ApplyTagPasses / ApplyEnv / FillDefaults / ValidateTags。
//
// # 严格模式（未知键拒载）
//
// 默认未知键被 yaml.v3 **静默丢弃**——对 200+ 字段的配置结构体，
// 「拼错一个键」会表现为「我配了但没生效」（静默走零值缺省），
// 排查要等到看日志、查文档、怀疑平台才定位到是自己拼错了。
//
// 传 WithStrict() 开启严格模式：未知键**直接拒载**，错误信息给出
// **嵌套路径**、**该层合法键清单**与**近似拼写建议**：
//
//	cfg, err := config.LoadBootstrap[AppConfig]("dev", config.WithStrict())
//	// config: 未知配置键 "llm.base_ur"（是否想写 "base_url"？）；该层合法键：
//	// api_key, base_url, timeout_ms
//
// 严格模式是**显式开启**的——它会让「之前一直能跑（因为键拼错被忽略）」的配置
// 开始报错，切换前需确认现有配置无误。
//
// 合法键判定与 yaml.v3 的字段语义**逐条对齐**（yaml tag 优先、无 tag 取小写
// 字段名、显式 `,inline` 拍平、内嵌未导出类型同样处理）——不一致会把合法键
// 误报成未知键。
//
// # 热更快照（Snapshot）
//
// `ConfigWatcher[T]` 管**来源**（Read/Watch/解析/重载节奏），它必须先 Reload 一次
// 才有值，`Get` 在那之前返 nil。而大量热更入口并不实现 ConfigSource：Nacos 的
// `Listen(func(*T))` 回调、K8s informer、管理端点的配置 POST——它们只是「把一份
// 已解析好的值交过来」。这一格由 `Snapshot[T]` 接住：
//
//	var defaults = Config{Port: 8080}
//	snap := config.NewSnapshot(&defaults) // 构造期注入默认值
//	client.Listen(snap.Publish)           // func(*T) 直接当回调
//	cur := snap.Get()                     // 永不 nil，读取方零判空
//
// 三条契约：**Get 永不返 nil**（默认值在构造期注入 ⇒ 判空样板不再随消费点扩散）；
// **值与代次同生同灭**（`Load()` 拿到的一致一对，不会「新值配旧代次」）；
// **代次单调唯一**（并发发布走 CAS，投影在发布单元上，回答「配置换过没有」——
// 指针比对会被「相同内容重新发布」和 A→B→A 骗过）。
//
// 发布出去的值**视为不可变**：Get 返回的就是那个指针（零拷贝），发布者不得在
// Publish 之后改它的字段。`Publish(nil)` 被忽略并保留上一份好值（Publish 必须
// 无返回值才能当回调直接传，而它最常被调用的位置是别人 SDK 的 goroutine——
// 那里没有我们的 recover）；想知道「有没有发布进去」，看 `Version()` 是否前进。
//
// # 配置文件约定
//
// 配置文件路径：etc/config-{env}.yaml
// env 由启动参数或环境变量决定，如 dev、prod。
//
// 生命周期: Stable
package config
