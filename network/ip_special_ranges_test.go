package network

import (
	"net"
	"testing"
)

// TestIPClassification_SharedSpecialUsePredicate 回归审计 F13：ServerIP 的
// 「外网」判定此前只排除 IsPrivate + loopback/link-local/组播/未指定，
// CGNAT（100.64/10）、TEST-NET（192.0.2/24 等）、240/4 保留段与 IETF 特殊段
// 全被当成外网上报；而 IsPublicIP 走 urlguard 清单判它们非公网——同一份
// 地址，两个导出函数结论相反。共用 isSpecialUseIP 后口径必须一致：
// IsPublicIP=false 的地址，classifyServerIP 不得给 external。
func TestIPClassification_SharedSpecialUsePredicate(t *testing.T) {
	private := []string{
		"10.0.0.1", "172.16.0.1", "192.168.1.1", // RFC1918
		"fd00::1", // IPv6 ULA
	}
	special := []string{
		"100.64.0.1",      // CGNAT 100.64/10
		"192.0.2.1",       // TEST-NET-1
		"198.51.100.1",    // TEST-NET-2
		"203.0.113.1",     // TEST-NET-3
		"240.0.0.1",       // 240/4 保留
		"255.255.255.255", // 广播（240/4 内）
		"192.0.0.1",       // IETF 协议指定
		"198.18.0.1",      // 网络基准测试
		"0.1.2.3",         // 0.0.0.0/8 "this network"
		"169.254.1.1",     // link-local
		"224.0.0.1",       // 组播
		"127.0.0.1",       // loopback
		"fe80::1",         // IPv6 link-local
	}
	public := []struct {
		s    string
		ip   net.IP
		want string
	}{
		{"8.8.8.8", net.ParseIP("8.8.8.8"), "8.8.8.8"},
		{"1.1.1.1", net.ParseIP("1.1.1.1"), "1.1.1.1"},
		{"2606:4700::1", net.ParseIP("2606:4700::1"), "2606:4700::1"},
		// v4-mapped 公网地址：String() 归一为 IPv4 文本（urlguard 同口径）。
		{"::ffff:8.8.8.8", net.ParseIP("::ffff:8.8.8.8"), "8.8.8.8"},
	}

	for _, s := range special {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("测试地址非法: %s", s)
		}
		if IsPublicIP(ip) {
			t.Errorf("IsPublicIP(%s) = true, want false（特殊用途段不是公网）", s)
		}
		ext, intn := classifyServerIP([]net.IP{ip})
		if ext != "" {
			t.Errorf("classifyServerIP(%s) external = %q, want \"\"（非公网不得冒充外网）", s, ext)
		}
		if intn != "" {
			t.Errorf("classifyServerIP(%s) internal = %q, want \"\"（非私网特殊段不参与内网归类）", s, intn)
		}
	}

	for _, s := range private {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("测试地址非法: %s", s)
		}
		if IsPublicIP(ip) {
			t.Errorf("IsPublicIP(%s) = true, want false", s)
		}
		ext, intn := classifyServerIP([]net.IP{ip})
		if ext != "" || intn != s {
			t.Errorf("classifyServerIP(%s) = (%q, %q), want (\"\", %q)", s, ext, intn, s)
		}
	}

	for _, tt := range public {
		if !IsPublicIP(tt.ip) {
			t.Errorf("IsPublicIP(%s) = false, want true", tt.s)
		}
		ext, intn := classifyServerIP([]net.IP{tt.ip})
		if ext != tt.want || intn != "" {
			t.Errorf("classifyServerIP(%s) = (%q, %q), want (%q, \"\")", tt.s, ext, intn, tt.want)
		}
	}
}

// TestIPClassification_LanIPsConsistent GetLanIPs 使用同一份特殊段判定：
// 收集面（isLanIP/lanIPs）与公网判定不得出现「IsPublicIP=true 仍被当 LAN」
// 或「非公网 IPv4 被漏收」的分裂。这里直接驱动纯函数 lanIPs，免依赖真实
// 网卡。
func TestIPClassification_LanIPsConsistent(t *testing.T) {
	ips := []net.IP{
		net.ParseIP("10.0.0.1"),    // 私网 → LAN
		net.ParseIP("100.64.0.1"),  // CGNAT → LAN（历史 GetLanIPs 口径）
		net.ParseIP("192.0.2.1"),   // TEST-NET → LAN（历史口径；不是公网）
		net.ParseIP("240.0.0.1"),   // 240/4 → LAN（历史口径）
		net.ParseIP("8.8.8.8"),     // 公网 → 不收
		net.ParseIP("127.0.0.1"),   // loopback → 不收
		net.ParseIP("169.254.1.1"), // link-local → 不收
		net.ParseIP("fd00::1"),     // 非 IPv4 → 不收
	}
	got := lanIPs(ips)
	want := map[string]bool{"10.0.0.1": true, "100.64.0.1": true, "192.0.2.1": true, "240.0.0.1": true}
	if len(got) != len(want) {
		t.Fatalf("lanIPs = %v, want %d 个（%v）", got, len(want), want)
	}
	for _, s := range got {
		if !want[s] {
			t.Errorf("lanIPs 多收了 %s（公网/loopback/link-local/非 IPv4 不得入选）", s)
		}
		if IsPublicIP(net.ParseIP(s)) {
			t.Errorf("lanIPs 收录了公网地址 %s——收集面与 IsPublicIP 口径相反", s)
		}
	}
}
