// Package governance 定义 kitex/hertz 共用的治理配置模板(audit 5.2)。
//
// 目标:业务只维护**一份** Nacos 治理配置模板,kitex 与 hertz 两侧各自
// 适配消费,不再各管一套格式。
//
// 收敛路线(分两阶段):
//   - 阶段 1(本包):统一 schema + 原子 Store。hertz 侧直接消费
//     (限流/超时中间件、httpx 重试策略);kitex 侧继续用既有 per-category
//     dataID(NewGovernanceConfig),通过 Parse 对齐字段语义。
//   - 阶段 2:kitex NewGovernanceConfig 迁移到同一份模板,per-category
//     dataID 转为模板内 category 字段。
//
// 配置格式(JSON,Nacos dataId 建议 "{service}.governance"):
//
//	{
//	  "version": 1,
//	  "retry": { "svc:Method": {"max_attempts": 3, "backoff_ms": 50, "max_backoff_ms": 1000, "jitter_ms": 20} },
//	  "timeout_ms": { "svc:Method": 200, "svc": 500 },
//	  "circuit_breaker": { "svc": {"error_rate_threshold": 0.5, "min_requests": 100, "open_ms": 10000} },
//	  "limiter": { "POST:/order": {"rate": 100, "burst": 200} }
//	}
//
// version 是 schema 版本（F14）：缺省按 1 解释，未知版本拒载；未知字段
// 同样拒载（DisallowUnknownFields，拼错字段不再静默落零值）。
//
// key 匹配约定:精确优先("svc:Method" / "METHOD:path"),其后前缀最长匹配
// ("svc"),最后全局 ""(可选)。
//
// 生命周期: Stable
package governance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/oekit/pkg/container"
)

// ErrInvalidConfig 是治理模板校验失败的 sentinel(用 errors.Is 判定)。
var ErrInvalidConfig = errors.New("governance: invalid config")

// configSchemaVersion 是当前支持的治理模板 schema 版本（F14）。模板里的
// version 缺省（0）按 1 解释；显式声明未知版本直接拒载——新版本可能带来
// 新字段语义，按旧版本静默解释等于把「不认识」伪装成「没配」。
const configSchemaVersion = 1

// RetryPolicy 是单个 key 的重试策略。
type RetryPolicy struct {
	// MaxAttempts 总尝试次数(含首次);<=1 表示不重试。
	MaxAttempts int `json:"max_attempts"`
	// BackOffMs 重试退避基数(毫秒,指数退避)。
	BackOffMs int `json:"backoff_ms,omitempty"`
	// MaxBackoffMs 退避上限(毫秒)。
	MaxBackoffMs int `json:"max_backoff_ms,omitempty"`
	// JitterMs 随机抖动上限(毫秒)。
	JitterMs int `json:"jitter_ms,omitempty"`
}

// CBPolicy 是单个 key 的熔断策略。
type CBPolicy struct {
	// ErrorRateThreshold 错误率阈值，**闭区间 [0,1]**（core#143：实现与文案
	// 此前写 (0,1)，0 与 1 实际都通过校验——文案失实会诱导运维把合法的
	// 端点值改掉重发一版配置）。端点语义按熔断器通行 ≥ 口径：达到
	// MinRequests 后错误率 ≥ 阈值即熔断——0 表示达到 MinRequests 即熔断
	// （错误率不可能 < 0），1 表示错误率满格（全部失败）才熔断。
	ErrorRateThreshold float64 `json:"error_rate_threshold"`
	// MinRequests 触发统计的最小请求数。
	MinRequests int64 `json:"min_requests"`
	// OpenMs 熔断开启时长(毫秒)。
	OpenMs int64 `json:"open_ms"`
}

// LimiterPolicy 是单个 key 的限流策略(令牌桶)。
type LimiterPolicy struct {
	// Rate 每秒允许的请求数。
	Rate int `json:"rate"`
	// Burst 桶容量(突发上限);0 表示取 Rate。
	Burst int `json:"burst,omitempty"`
}

// Config 是统一治理模板。所有 map 的 key 为
// "service:Method"(kitex)或 "METHOD:path"(hertz),省略冒号后缀表示
// service/path 级默认。
type Config struct {
	// Version 是模板 schema 版本（F14）：缺省/0 按当前版本 1 解释，Parse
	// 会把缺省值补成 1；显式未知版本（>1 或负数）拒载。新增破坏性字段
	// 语义时递增 configSchemaVersion 并在此说明迁移。
	Version int `json:"version,omitempty"`

	Retry          map[string]RetryPolicy   `json:"retry,omitempty"`
	TimeoutMs      map[string]int           `json:"timeout_ms,omitempty"`
	CircuitBreaker map[string]CBPolicy      `json:"circuit_breaker,omitempty"`
	Limiter        map[string]LimiterPolicy `json:"limiter,omitempty"`
}

// Parse 从 Nacos 配置内容(JSON)解析并校验治理模板。
//
// 解析失败的错误链同时挂 ErrInvalidConfig 哨兵与 json 的原始错误（双 %w，
// core#118）——*json.SyntaxError / *json.UnmarshalTypeError 经 errors.As
// 可辨，UnmarshalTypeError 自带的 Struct/Field 结构化定位不丢失，配置解析
// 失败可按错误类型分流（语法损坏 vs 字段类型不符）。%v 会把链拍平成纯
// 文本，两类失败不可区分（kitx#70 同款缺陷）。
//
// F14：解码开启 DisallowUnknownFields——字段拼错（timeoutms/backoffms）不再
// 静默落零值让治理策略失效；version 缺省补 1，未知版本由 Validate 拒载。
//
// json/v2（GOEXPERIMENT=jsonv2）兼容性已验证（2026-12-24）：v1 API 在实验
// 模式下经兼容垫片合成 v1 错误形状，*json.SyntaxError / *json.UnmarshalTypeError
// 的 errors.As 分流面与错误文案在默认/jsonv2 两模式逐例一致，governance
// 测试套件双模式全绿——消费方按本函数文档的错误链分流不受 jsonv2 迁移影响。
func Parse(data []byte) (*Config, error) {
	cfg := &Config{}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		// Decoder 对截断/空输入报 io.EOF / io.ErrUnexpectedEOF，而历史
		// json.Unmarshal 报 *json.SyntaxError（core#118 钉住的类型分流面）。
		// 用 Unmarshal 复跑一次取回带 msg 的规范 SyntaxError，错误链的
		// 可编程判定不退步（仅在 EOF 分支付出这一次解析）。
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			var probe any
			if uerr := json.Unmarshal(data, &probe); uerr != nil {
				err = uerr
			}
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	// Decoder.Decode 只消费第一个 JSON 值；补一次 EOF 探测，保持历史
	// json.Unmarshal「整段必须是单一 JSON 值」的严格口径（尾随垃圾拒载）。
	//
	// 用 errors.Is(err, io.EOF) 判定正常结束；尾随非法 JSON 时 Decode 返回
	// *json.SyntaxError 等原始错误，必须经双 %w 挂回错误链（core#118 同口径，
	// core#deep-1223）——此前丢弃 err 只报「尾随数据」，errors.As 无法分流
	// 「语法损坏 vs 尾随合法 JSON 值」。
	var extra json.RawMessage
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		// 正常结束：首个 JSON 值之后只有空白。
	case err == nil:
		return nil, fmt.Errorf("%w: unexpected trailing data after governance config", ErrInvalidConfig)
	default:
		return nil, fmt.Errorf("%w: unexpected trailing data after governance config: %w", ErrInvalidConfig, err)
	}
	// JSON 字面量 null 解码进结构体指针是 no-op（不报错、结构体保持零值），
	// 与同类的「空值形态」（空串/截断/垃圾/[]）的 fail-closed 口径相悖：
	// 模板渲染成 null 时治理策略会被整体清空而发布方零感知（core#374）。
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil, fmt.Errorf("%w: top-level JSON null is not a governance config", ErrInvalidConfig)
	}
	if cfg.Version == 0 {
		cfg.Version = configSchemaVersion
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate 校验模板字段语义(非法值直接拒绝,避免坏配置毒化运行时)。
func (c *Config) Validate() error {
	// 版本：0（零值/缺省）按当前版本解释，其余未知版本拒载。直接构造
	// Config{} 调 Validate 的零值语义也走这一支（不要求调用方先补版本）。
	v := c.Version
	if v == 0 {
		v = configSchemaVersion
	}
	if v != configSchemaVersion {
		return fmt.Errorf("%w: unsupported schema version %d (supported: %d)", ErrInvalidConfig, c.Version, configSchemaVersion)
	}
	for key, r := range c.Retry {
		if r.MaxAttempts < 0 || r.MaxAttempts > 10 {
			return fmt.Errorf("%w: retry[%q].max_attempts=%d out of range [0,10]", ErrInvalidConfig, key, r.MaxAttempts)
		}
		if r.BackOffMs < 0 || r.MaxBackoffMs < 0 || r.JitterMs < 0 {
			return fmt.Errorf("%w: retry[%q] negative backoff/jitter", ErrInvalidConfig, key)
		}
	}
	for key, ms := range c.TimeoutMs {
		// ms=0 拒绝：kitex 对 <=0 走"无超时"fast path（等价关闭超时保护，
		// server hang 时请求无限堆积）。chain.Timeout(0) 现与 lifecycle 同口径
		// 定义为「显式无超时」（core#117），模板里的 0 不再承担「关闭超时」
		// 的歧义语义——清空超时用删除 timeout_ms 段表达，不靠 0 值。
		if ms <= 0 {
			return fmt.Errorf("%w: timeout_ms[%q]=%d must be positive", ErrInvalidConfig, key, ms)
		}
	}
	for key, cb := range c.CircuitBreaker {
		if cb.ErrorRateThreshold < 0 || cb.ErrorRateThreshold > 1 {
			// 文案与实现同口径（core#143）：校验是闭区间 [0,1]，与 retry 的
			// "[0,10]" 同格式——写 (0,1) 会诱导运维误以为端点值非法。
			return fmt.Errorf("%w: circuit_breaker[%q].error_rate_threshold out of range [0,1]", ErrInvalidConfig, key)
		}
		if cb.MinRequests < 0 {
			// F14：负数最小请求数没有语义（统计窗口永远达不到，熔断静默
			// 失效）；0 合法（由消费方决定策略级默认）。
			return fmt.Errorf("%w: circuit_breaker[%q].min_requests=%d must be >= 0", ErrInvalidConfig, key, cb.MinRequests)
		}
		if cb.OpenMs < 0 {
			return fmt.Errorf("%w: circuit_breaker[%q].open_ms negative", ErrInvalidConfig, key)
		}
	}
	for key, l := range c.Limiter {
		if l.Rate <= 0 {
			return fmt.Errorf("%w: limiter[%q].rate must be > 0", ErrInvalidConfig, key)
		}
		if l.Burst < 0 {
			return fmt.Errorf("%w: limiter[%q].burst negative", ErrInvalidConfig, key)
		}
	}
	return nil
}

// Store 是原子替换的配置持有者:消费方 Load 拿到的是不可变快照,
// 发布方 Update 整体替换 — 读侧无锁、无部分更新可见。
//
// 值与版本绑在**同一个原子单元**里发布:拆成两个原子变量的实现,读者会在
// 跨字段的交错窗口拿到「新值配旧代次」的自相矛盾对(core#79 实测 20 万次
// Update 观察到 345 次)——按 Version()==last 判断变化的消费方会漏判,
// 派生状态停留在旧配置。
//
// 机制单源(#535):单元发布/CAS 推进代次/一致读下沉为
// pkg/container.VersionedCell(值内嵌——零值 cell 的 Load 返回零值对、首次
// Publish 从 gen 0 推进到 1,零值 Store 可用与并发 Update 的并发安全都由
// cell 的零值语义原生兜住,core#193);本类型只保留领域皮——「nil→空配置」
// 「Update 入库前深拷贝」「NewStore 初始版本为 0」的口径在包装层实现。
// 同构范式 config.Snapshot 亦已改薄同一机制单元的包装。
type Store struct {
	// cell 是发布值的机制单元(pkg/container.VersionedCell,#535):值与版本
	// 同生同灭,读侧一次 Load 拿到一致的一对,不存在「配置换过但版本没动」
	// 的窗口。gen==0 当且仅当从未 Update——NewStore 的 gen 0 基线由 initial
	// 承载,cell 在首次 Update 前保持零值。
	cell container.VersionedCell[*Config]

	// initial 是 NewStore 注入的 gen 0 基线快照(构造期深拷贝)。VersionedCell
	// 只在 Publish 时推进代次(首次 Publish 即 gen 1),而 NewStore 契约要求
	// 「初始版本为 0」——基线不入 cell,读侧在 gen==0(尚无 Update)时返回它。
	// 构造后只读,并发读安全;零值 Store 为 nil → 空配置(core#193)。
	initial *Config
}

// NewStore 用初始配置建 Store(nil 合法,视为空配置)。初始版本为 0,
// 此后每次 Update +1。入参在入库前深拷贝——发布方之后对 cfg 的任何
// 改写都不会波及已发布快照(见 Update)。
func NewStore(cfg *Config) *Store {
	// 基线不入 cell:NewStore 契约是「初始版本为 0」,而 VersionedCell 的
	// 发布一律推进代次——gen 0 基线由 initial 字段承载(见 Store.initial)。
	return &Store{initial: deepCopyConfig(cfg)}
}

// Load 返回当前配置快照(不可变;消费方不得修改,发布方也改不到——
// Update 入库前深拷贝,发布方复用/改写入参不影响已发布快照)。
//
// 零值 Store 可用(core#193):返回空配置——零值嵌入(`var gov Store` /
// `type S struct{ gov Store }`)不再在首个请求上 nil 解引用;与
// NewStore(nil) 的「nil 合法,视为空配置」语义一致。
func (s *Store) Load() *Config {
	if v, gen := s.cell.Load(); gen > 0 {
		return v
	}
	// gen 0 = 尚无 Update:返回 NewStore 的初始基线;零值 Store 的基线为
	// nil → 空配置(零值可用,core#193)。
	if s.initial != nil {
		return s.initial
	}
	return &Config{}
}

// Version 返回配置版本号(每次 Update +1),消费方可据此判断是否变化。
// 版本是发布单元的投影(与值同一次原子替换,#535),因此「看到新值」必然
// 「看到新版本」;Load() 与 Version() 两次调用之间若插进一次 Update,
// 版本只会**偏新**不会偏旧——最多多重建一次派生状态,不会漏判
// (core#79)。要一次拿到一致的一对请用 LoadVersion。
func (s *Store) Version() int64 {
	return int64(s.cell.Version())
}

// LoadVersion 一次返回一致的一对:当前配置与它的版本号。需要「拿到值的
// 同时知道它是第几代」(典型:据此决定派生状态要不要重建)时用它,而不是
// Load() + Version() 两次调用——两次调用之间可能插进一次 Update,拿到的
// 值与版本来自不同代。
func (s *Store) LoadVersion() (*Config, int64) {
	if v, gen := s.cell.Load(); gen > 0 {
		return v, int64(gen)
	}
	if s.initial != nil {
		return s.initial, 0
	}
	return &Config{}, 0
}

// Update 原子替换配置(nil 合法,等价空配置)并递增版本。
//
// 入参**入库前深拷贝**(core#80):此前只存指针,发布方在 Update 之后继续
// 改自己的 cfg(复用同一结构体补字段、异步补默认值),已发布快照被静默
// 改写而版本不前进——消费方按版本判「没变化」,永久用旧派生状态;并发下
// 发布方写 map 与消费方读 map 构成数据竞争。深拷贝后发布方怎么改入参
// 都不影响快照,「不可变快照」承诺对发布方与消费方同时成立。
//
// 并发安全:多个发布者同时调用,每次成功发布恰好推进一版(CAS 循环,
// 机制单源 VersionedCell,#535),版本不会重复、不会回退。
func (s *Store) Update(cfg *Config) {
	if cfg == nil {
		// nil 合法 → 空配置(领域皮):VersionedCell 对指针 nil 是「原样发布
		// 并推进代次」(#535,机制层不解读),nil 拦截必须在 Publish 之前。
		cfg = &Config{}
	}
	// 零值 Store 首次 Update(core#193):零值 cell 视作 gen 0,发布推进到
	// gen 1(VersionedCell 零值发布语义,并发 Update 由 cell 内 CAS 兜住,
	// 不重不漏)。
	s.cell.Publish(deepCopyConfig(cfg))
}

// deepCopyConfig 深拷贝治理模板的四个 map(值类型元素,一层条目拷贝即完整)。
// nil map 保持 nil——与零值 Config 的形态一致,Lookup 侧对 nil map 已有兜底。
func deepCopyConfig(cfg *Config) *Config {
	out := &Config{}
	if cfg == nil {
		return out
	}
	out.Version = cfg.Version
	if cfg.Retry != nil {
		out.Retry = make(map[string]RetryPolicy, len(cfg.Retry))
		for k, v := range cfg.Retry {
			out.Retry[k] = v
		}
	}
	if cfg.TimeoutMs != nil {
		out.TimeoutMs = make(map[string]int, len(cfg.TimeoutMs))
		for k, v := range cfg.TimeoutMs {
			out.TimeoutMs[k] = v
		}
	}
	if cfg.CircuitBreaker != nil {
		out.CircuitBreaker = make(map[string]CBPolicy, len(cfg.CircuitBreaker))
		for k, v := range cfg.CircuitBreaker {
			out.CircuitBreaker[k] = v
		}
	}
	if cfg.Limiter != nil {
		out.Limiter = make(map[string]LimiterPolicy, len(cfg.Limiter))
		for k, v := range cfg.Limiter {
			out.Limiter[k] = v
		}
	}
	return out
}

// LookupTimeout 按 "svc:Method" → "svc" → service 前缀最长匹配("com.example"
// 命中 "com.example.svc",按「.」段边界) → "" 顺序取超时(毫秒);无命中返回 (0,false)。
func (c *Config) LookupTimeout(svc, method string) (int, bool) {
	return lookup(c.TimeoutMs, svc, method)
}

// LookupRetry 顺序同 LookupTimeout,取重试策略。
func (c *Config) LookupRetry(svc, method string) (RetryPolicy, bool) {
	v, ok := lookupPolicy(c.Retry, svc, method)
	return v, ok
}

// LookupLimiter 按 "METHOD:path" → "path" → path 前缀最长匹配(按「/」段边界,
// method 限定的 "GET:/order" 优先于裸 "/order") → "" 顺序取限流策略。
func (c *Config) LookupLimiter(method, path string) (LimiterPolicy, bool) {
	v, _, ok := lookupPolicyKey(c.Limiter, method, path)
	return v, ok
}

// LookupLimiterKey 行为同 LookupLimiter,额外返回实际命中的配置键
// ("METHOD:path" / "path" / "")。消费方应优先用配置键(而非原始请求路径)
// 做限流桶分片——高基数 path(如 /order/123)在粗粒度(前缀/全局)策略下
// 若按原始 path 建桶,桶表会无界增长。
func (c *Config) LookupLimiterKey(method, path string) (LimiterPolicy, string, bool) {
	return lookupPolicyKey(c.Limiter, method, path)
}

func lookup[T any](m map[string]T, svc, method string) (T, bool) {
	var zero T
	if m == nil {
		return zero, false
	}
	if v, ok := m[svc+":"+method]; ok {
		return v, true
	}
	if v, ok := m[svc]; ok {
		return v, true
	}
	// 前缀档（core#78）：service 按「.」段前缀从长到短匹配——com.example
	// 命中 com.example.svc。没有这一档时，按 service 前缀统一配置的治理
	// 策略对高基数 service 名静默失效（与包 doc「前缀最长匹配」契约矛盾）。
	// 候选段直接在 svc 上以 LastIndexByte 从长到短游走（core#141）：此前
	// 先物化前缀切片再整体倒置，每次查询一次 slice 分配；这里候选键是
	// svc 的子串，map 查找零分配——限流/超时中间件的每请求热路径。
	for i := strings.LastIndexByte(svc, '.'); i > 0; i = strings.LastIndexByte(svc[:i], '.') {
		if v, ok := m[svc[:i]]; ok {
			return v, true
		}
	}
	v, ok := m[""]
	return v, ok
}

func lookupPolicy[T any](m map[string]T, full, prefix string) (T, bool) {
	return lookup(m, full, prefix)
}

// LookupPathKey 按「METHOD:path → path → path 段前缀（每档先试 method
// 限定键再试裸 path 键）→ 空键」的降级链在 m 里查配置，返回命中的配置键。
//
// 泛型出口（core#269，hertz#233 建议项 1 兑现）：hertz/governance 此前
// 同构本地化了一份 lookupTimeoutKey + pathSegmentPrefixes（物化切片
// 每请求分配）——本函数把 core#141 的零分配 LastIndexByte 游走实现
// 开放给框架适配层，hertz 删除本地副本整体替换。lookupPolicyKey 的
// 内部实现即本函数。
func LookupPathKey[T any](m map[string]T, method, path string) (T, string, bool) {
	return lookupPolicyKey(m, method, path)
}

func lookupPolicyKey[T any](m map[string]T, method, path string) (T, string, bool) {
	var zero T
	if m == nil {
		return zero, "", false
	}
	if v, ok := m[method+":"+path]; ok {
		return v, method + ":" + path, true
	}
	if v, ok := m[path]; ok {
		return v, path, true
	}
	// 前缀档（core#78）：path 按「/」段前缀从长到短逐档试，每档先试
	// method 限定键（"GET:/order" 比 "/order" 更具体，命中即返回），再试
	// 裸 path 键。命中的是**配置键**而非原始 path：LookupLimiterKey 借此
	// 把粗粒度键交给消费方做限流桶分片（桶表有界）。
	// core#141：候选段直接在 path 上游走（零切片分配）；method 限定键仍需
	// 每档拼一次完整键（map[string]T 的键查找绕不开），命中时复用同一串
	// 作返回键——命中路径上的第二次拼接（旧实现拼了两次）就此消灭；
	// method 也不再从 full 反推（TrimSuffix 侧的 ":"+prefix 拼接同样省掉）。
	for i := strings.LastIndexByte(path, '/'); i > 0; i = strings.LastIndexByte(path[:i], '/') {
		p := path[:i]
		k := method + ":" + p
		if v, ok := m[k]; ok {
			return v, k, true
		}
		if v, ok := m[p]; ok {
			return v, p, true
		}
	}
	v, ok := m[""]
	return v, "", ok
}
