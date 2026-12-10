module github.com/oekit/core/transport/hertzbridge

go 1.26.0

// 嵌套模块：Hertz → core/transport 适配单源（middleware#177/#180、hertz#216）。
//
// 为什么要独立成模块（2026-11-28 治理审计）：cloudwego/hertz 此前平铺在
// core 根 go.mod——core 是基础层（GO_FLOOR_BASE_LAYER），13 个仓 require
// core，hertz 的框架版本选择权却交给基础层；且 DESC 承诺 transport「仅
// 标准库」。全仓唯一生产消费点就是本子包，拆分 import 路径不变。
//
// 隔离方向是「父←子」：只 import core 根的消费者不拉进 hertz。
require (
	github.com/cloudwego/hertz v0.10.6
	github.com/oekit/core v0.23.1
)

require (
	github.com/bytedance/gopkg v0.1.4 // indirect
	github.com/bytedance/sonic v1.15.0 // indirect
	github.com/bytedance/sonic/loader v0.5.0 // indirect
	github.com/cloudwego/base64x v0.1.6 // indirect
	github.com/fsnotify/fsnotify v1.5.4 // indirect
	github.com/klauspost/cpuid/v2 v2.2.9 // indirect
	github.com/tidwall/gjson v1.14.4 // indirect
	github.com/tidwall/match v1.1.1 // indirect
	github.com/tidwall/pretty v1.2.0 // indirect
	github.com/twitchyliquid64/golang-asm v0.15.1 // indirect
	golang.org/x/arch v0.0.0-20210923205945-b76863e36670 // indirect
	golang.org/x/sys v0.30.0 // indirect
	google.golang.org/protobuf v1.34.1 // indirect
)

replace github.com/oekit/core => ../../
