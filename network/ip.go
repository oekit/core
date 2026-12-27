package network

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"strings"

	"github.com/oekit/core/internal/logkey"
	"github.com/oekit/pkg/urlguard"
)

// IsPublicIP 判断 IP 是否是公网（全球可路由单播）IP。
//
// 判定统一走 isSpecialUseIP（单一判定源，F13）：标准库的 loopback /
// link-local / 组播 / 未指定 / 私网 + pkg/urlguard.IsBlockedIP 的 IANA
// 特殊用途段清单（CGNAT 100.64/10、TEST-NET 三段、240/4 保留、IETF 协议
// 段、基准测试段、IPv6 文档/过渡段等）。「是否公网」与 ServerIP 的内外网
// 归类（classifyServerIP）、GetLanIPs 的收集面共用同一份判定——同一个
// 地址不会在 IsPublicIP 里「非公网」、在 ServerIP 里又是「外网」。
//
// 其余 IPv4 与 **IPv6 全球单播地址**（如 2606:4700::1）返回 true——
// 此前实现所有 IPv6 一律 false（core#53）。
func IsPublicIP(ip net.IP) bool {
	return !isSpecialUseIP(ip)
}

// isSpecialUseIP 判断 ip 是否属于**非全球可路由**的特殊用途地址：私网、
// loopback、link-local、组播、未指定、CGNAT、TEST-NET、240/4 保留与
// IETF 协议指定段等。判定单源（F13）：
//   - 标准库方法覆盖 loopback / link-local / 组播 / 未指定 / 私网
//     （IsPrivate：10/8、172.16/12、192.168/16 及 IPv6 ULA fc00::/7）；
//   - **特殊用途段判定单源在 pkg/urlguard.IsBlockedIP**（core#132 治本）：
//     IANA 特殊段知识（IPv4 的 0.0.0.0/8、CGNAT 100.64/10、192.0.0.0/24、
//     基准测试 198.18/15、TEST-NET 三段、保留段 240/4；IPv6 的
//     IPv4-compatible ::/96、NAT64 64:ff9b::/96 与 64:ff9b:1::/48、discard-only
//     100::/64、dummy 100:0:0:1::/64、Teredo、benchmarking、ORCHID/ORCHIDv2、
//     文档段 2001:db8::/32 与 3fff::/20、6to4 2002::/16、SRv6 5f00::/16、
//     site-local fec0::/10）全在 urlguard 的缺省阻断清单里，本包不再自持
//     清单、不靠注释手工对账（#297 加段就是三处联动）；
//   - nil 视为特殊（不是地址，不能作为公网/外网上报）。
func isSpecialUseIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() ||
		ip.IsUnspecified() || ip.IsPrivate() {
		return true
	}
	// net.IP 标准方法未覆盖的特殊段（core#98 的 0.0.0.0/8、fec0::/10，
	// core#73 的 ::/96 等）全在 urlguard 的缺省阻断清单里；v4-mapped 写法
	// （::ffff:127.0.0.1）由 stdlib 方法与 urlguard 的 To4 归一化同判。
	return urlguard.IsBlockedIP(ip)
}

// IsIPv4 判断是否是 IPv4 地址。
func IsIPv4(ip net.IP) bool {
	return ip.To4() != nil
}

// collectInterfaceIPs 一次 net.InterfaceAddrs 取址并摘出 IP（core#134 单源）：
// GetLanIPs / ServerIPString / ServerIP / GetLocalIP 的过滤谓词各不相同，
// 「遍历 addrs → 断言 *net.IPNet → 取 IP」的循环此前复制四份；现收敛到这
// 一个取址点，各函数变为谓词 + 归约（纯函数谓词可用注入 IP 列表驱动测试，
// classifyServerIP 先例）。调用方共享同一 []net.IP 切片（只读，不修改元素）。
func collectInterfaceIPs() ([]net.IP, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, address := range addrs {
		if ipnet, ok := address.(*net.IPNet); ok {
			ips = append(ips, ipnet.IP)
		}
	}
	return ips, nil
}

// GetLanIPs 获取局域网本地 IP 地址列表。
func GetLanIPs() ([]string, error) {
	ips, err := collectInterfaceIPs()
	if err != nil {
		return nil, err
	}
	return lanIPs(ips), nil
}

// lanIPs 是 GetLanIPs 的纯函数核心（便于注入地址列表测试）：筛选非公网
// IPv4，排除 loopback / link-local（它们不可被其他节点拨号）。「非公网」
// 与 IsPublicIP / classifyServerIP 共用 isSpecialUseIP（F13 单源）——
// CGNAT/TEST-NET/240/4 等特殊段的归类三处不再各判各的。
func lanIPs(ips []net.IP) []string {
	var out []string
	for _, ip := range ips {
		if !ip.IsLoopback() &&
			!ip.IsLinkLocalMulticast() &&
			!ip.IsLinkLocalUnicast() &&
			IsIPv4(ip) &&
			isSpecialUseIP(ip) {
			out = append(out, ip.String())
		}
	}
	return out
}

// HostName 返回主机名。
func HostName() string {
	host, _ := os.Hostname()
	return host
}

// dialableIPv4 报告 ip 是否是可用作本机注册地址的 IPv4：必须可拨号——非回环、
// 非未指定、非链路本地（169.254/16 只在单链路有效，跨节点不可拨号）、非组播
// （224/4 不是单播）。GetLocalIP 的 POD_IP 分支、网卡回退分支与 ServerIPString
// 共用同一判据（core#87/#120/#375）：同一个地址不会在 POD_IP 分支被拒、
// 却从网卡回退或 ServerIPString 原样漏出。v4-mapped 写法（::ffff:x.x.x.x）
// 由 net.IP 标准方法同判。
func dialableIPv4(ip net.IP) bool {
	return ip.To4() != nil &&
		!ip.IsLoopback() &&
		!ip.IsUnspecified() &&
		!ip.IsLinkLocalUnicast() &&
		!ip.IsMulticast()
}

// ServerIPString 返回所有服务器 IP 的逗号分隔字符串（仅可拨号 IPv4：排除
// 回环、未指定、链路本地与组播，判据单源 dialableIPv4，core#375）。
func ServerIPString() string {
	ips, err := collectInterfaceIPs()
	if err != nil {
		return ""
	}
	var out []string
	for _, ip := range ips {
		if dialableIPv4(ip) {
			out = append(out, ip.String())
		}
	}
	return strings.Join(out, ",")
}

// ServerIP 返回服务器的外网 IP 和内网 IP。
//
// 内外网判定不再做字符串前缀匹配——旧实现把 172.16/12 私网判成外网
// （纯内网部署下注册中心拿到的地址是错的），又把全部 192.x.x.x 判成内网，
// `127.` 分支更是 loopback 过滤后的死代码（core#54）。现统一走
// net.IP 标准方法 + isSpecialUseIP（见 classifyServerIP），IPv4 与 IPv6
// 同一条判定线；F13 起 CGNAT/TEST-NET/240/4 等非公网特殊段不再被当外网
// 上报（此前把 192.0.2.1 钉成 external，与 IsPublicIP 结论相反）。
func ServerIP() (externalIP, internalIP string) {
	ips, err := collectInterfaceIPs()
	if err != nil {
		return "", ""
	}
	return classifyServerIP(ips)
}

// classifyServerIP 对一组接口 IP 做内外网归类，返回 (外网 IP, 内网 IP)；
// 同侧多个地址时后见者胜（与历史行为一致）。它是 ServerIP 的纯函数核心，
// 便于脱离真实网卡测试。
//
// 内网 = net.IP.IsPrivate（10/8、172.16/12、192.168/16 及 IPv6 ULA fc00::/7）；
// 外网 = **非特殊用途**的可路由单播（isSpecialUseIP 取反，F13）；其余特殊段
// （CGNAT、TEST-NET、240/4、IETF 保留、loopback、link-local、组播、未指定）
// 不参与归类——它们既不是公网外网，也不该冒充内网。F13 前这里的「外网」
// 只排私网，把 100.64/10、192.0.2/24 等判成外网，与同包 IsPublicIP 的
// 结论相反（注册中心会拿到不可路由的地址）。
func classifyServerIP(ips []net.IP) (externalIP, internalIP string) {
	for _, ip := range ips {
		if ip == nil {
			continue
		}
		if ip.IsPrivate() {
			internalIP = ip.String()
			continue
		}
		if isSpecialUseIP(ip) {
			continue
		}
		externalIP = ip.String()
	}
	return externalIP, internalIP
}

// GetServerIP 返回服务器 IP，优先返回外网 IP。
func GetServerIP() string {
	eIP, iIP := ServerIP()
	if eIP != "" {
		return eIP
	}
	return iIP
}

// errNoLocalIP 是 GetLocalIP 网卡探测拿不到可用地址时的哨兵错误（包级唯一，
// 便于调用方 errors.Is 判定，替代每处 errors.New 的匿名错误）。
var errNoLocalIP = errors.New("network: no suitable local IP found")

// GetLocalIP 返回本机首选非回环 IPv4 地址。
// 优先读取 POD_IP 环境变量（K8s 注入），其次遍历网卡获取第一个非回环 IPv4。
// 未找到时返回错误。这是 ekit 中获取本机 IP 的唯一实现，
// 注册面消费方（registry/netutil、nns/client/register，经 GetPodIP）
// 应委托至此，避免逻辑重复——名单曾写 uidgen、nacos，是 ekit 单体时代
// 残留，两处全目录零引用（core#223）。
//
// POD_IP 经 net.ParseIP 校验，必须是 IPv4 且**可拨号**（非回环、非未指定、
// 非链路本地、非组播——本函数契约是「非回环 IPv4」，core#87 只挡了「形状
// 非法」，core#120 补上「回环/未指定」，core#375 补齐「链路本地 169.254/16
// 与组播 224/4」）：注入串写错（not-an-ip、带端口的 1.2.3.4:8080、IPv6）与
// 语义非法（127.0.0.1 等回环、0.0.0.0 未指定、169.254.x 链路本地、224.x 组播
// ——以它们注册的实例不可被其他节点拨号，同文件 GetPodIP 失败返回 error）
// 都不再原样返回（core#87 此前 err=nil 且错误地址直达注册面，与同文件其余
// 路径的 fail-closed 口径相反）——非法值打 WARN 后忽略，回退网卡探测；
// 判据单源 dialableIPv4，用 net.IP 标准方法，v4-mapped 写法
// （::ffff:127.0.0.1）同判。网卡回退分支用同一判据（core#375）。
func GetLocalIP() (string, error) {
	if ip := os.Getenv("POD_IP"); ip != "" {
		if p := net.ParseIP(ip); p != nil && dialableIPv4(p) {
			// 规范化输出（与网卡回退分支 / ServerIPString 同口径）：v4-mapped
			// 写法（::ffff:a.b.c.d）被接受后必须收敛成点分十进制 IPv4，不能把
			// 含冒号的原始注入串透给注册面（nns/client 原样落 registry.Instance.IP）。
			return p.String(), nil
		}
		// 非法/非 IPv4/回环/未指定/链路本地/组播：不中断（拿不到 IP 的代价是
		// 注册不可达，回退探测仍有救），但必须可观测——静默忽略等于把
		// 「注入错了」藏起来。
		slog.Warn("network: POD_IP 不是合法的非回环 IPv4，忽略并回退网卡探测",
			"component", "network.podip", "pod_ip", ip)
	}
	ips, err := collectInterfaceIPs()
	if err != nil {
		return "", err
	}
	for _, ip := range ips {
		if dialableIPv4(ip) {
			return ip.String(), nil
		}
	}
	return "", errNoLocalIP
}

// GetPodIP 返回本机 IP 地址（GetLocalIP 的便捷入口）：优先读取 POD_IP
// 环境变量，其次遍历网卡；失败时**返回 error**（不再回退 127.0.0.1）——
// 回环地址对其他节点不可拨号，以它注册出去的实例永远无法被拨通，静默回退
// 是 fail-open 脚枪（IPv6-only 环境、POD_IP 未注入、多网卡取不到 IPv4 都
// 会走到这里）。失败时打 ERROR 日志留痕（「注册为什么失败」的第一现场），
// 并把原始 error 原样上抛，调用方（registry/netutil、nns/client/register）
// 必须 fail-closed 拒绝注册。
func GetPodIP() (string, error) {
	return getPodIP(GetLocalIP)
}

// getPodIP 是 GetPodIP 的可测内核（local 注入便于测试失败路径）。
func getPodIP(local func() (string, error)) (string, error) {
	ip, err := local()
	if err != nil {
		// 字段名用单源 logkey.Err（core#149）：此前手写 "error" 与矩阵统一的
		// "err" 真实分裂——按 err 检索 GetPodIP 告警查不到这条记录。
		slog.Error("network: GetLocalIP 失败——无可用本机 IP，注册侧应 fail-closed 拒绝（oekit#141）",
			"component", "network.podip", logkey.Err, err)
		return "", err
	}
	return ip, nil
}
