package network

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// TestGetPodIPReturnsErrorOnFailure 钉住 fail-closed：GetLocalIP 失败时
// GetPodIP 返回 error 与空串（不再回退 127.0.0.1），并打 ERROR 日志留痕
// （oekit#141：注册侧 fail-closed 拒绝的第一现场）。
func TestGetPodIPReturnsErrorOnFailure(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	wantErr := errors.New("network: no suitable local IP found")
	ip, err := getPodIP(func() (string, error) { return "", wantErr })
	if ip != "" {
		t.Fatalf("失败时返回 ip = %q，want 空串（不再回退 127.0.0.1）", ip)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v（原始错误必须原样上抛）", err, wantErr)
	}
	out := buf.String()
	if !strings.Contains(out, "ERROR") {
		t.Errorf("失败必须打 ERROR 级日志，实际输出：\n%s", out)
	}
	for _, want := range []string{"network.podip", "no suitable local IP", "oekit#141"} {
		if !strings.Contains(out, want) {
			t.Errorf("失败日志应包含 %q，实际输出：\n%s", want, out)
		}
	}
}
