package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// env 把 map 包装成 os.Getenv 的形状，便于构造用例。
func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func validToken() string { return strings.Repeat("a", 32) }

func TestLoadDefaults(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{
		"GATEWAY_TOKEN": validToken(),
	}))
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}

	if got := cfg.BaseURL.String(); got != "http://music-dl:8080" {
		t.Errorf("默认上游地址 = %q，期望 http://music-dl:8080", got)
	}
	if cfg.ListenAddr != ":8080" {
		t.Errorf("默认监听 = %q，期望 :8080", cfg.ListenAddr)
	}
	if cfg.UpstreamTimeout != 10*time.Second {
		t.Errorf("默认超时 = %v，期望 10s", cfg.UpstreamTimeout)
	}
	if cfg.SwitchThreshold != 0.75 {
		t.Errorf("默认阈值 = %v，期望 0.75", cfg.SwitchThreshold)
	}
	if cfg.HasUpstreamCredentials() {
		t.Error("未配置账号时 HasUpstreamCredentials 应为 false")
	}
	if cfg.RateLimitPerMin != 120 {
		t.Errorf("默认限流 = %d，期望 120", cfg.RateLimitPerMin)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{
		"GATEWAY_TOKEN":              validToken(),
		"MUSICDL_BASE_URL":           "http://192.168.1.9:9000/",
		"MUSICDL_ADMIN_USERNAME":     "admin",
		"MUSICDL_ADMIN_PASSWORD":     "p@ss word",
		"GATEWAY_PORT":               "9001",
		"MUSICDL_TIMEOUT":            "3s",
		"MUSICDL_SWITCH_THRESHOLD":   "0.6",
		"GATEWAY_LOG_LEVEL":          "debug",
		"GATEWAY_RATE_LIMIT_PER_MIN": "0",
	}))
	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}

	// 末尾斜杠必须去掉，否则拼路径会变成 //music/login
	if got := cfg.BaseURL.String(); got != "http://192.168.1.9:9000" {
		t.Errorf("上游地址 = %q", got)
	}
	// 密码里的空格要保留
	if cfg.AdminPassword != "p@ss word" {
		t.Errorf("密码被改动了: %q", cfg.AdminPassword)
	}
	if cfg.ListenAddr != ":9001" {
		t.Errorf("监听 = %q", cfg.ListenAddr)
	}
	if cfg.UpstreamTimeout != 3*time.Second {
		t.Errorf("超时 = %v", cfg.UpstreamTimeout)
	}
	if cfg.SwitchThreshold != 0.6 {
		t.Errorf("阈值 = %v", cfg.SwitchThreshold)
	}
	if cfg.RateLimitPerMin != 0 {
		t.Errorf("限流 = %d，期望 0（关闭）", cfg.RateLimitPerMin)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := []struct {
		name string
		kv   map[string]string
		want string // 期望错误信息包含的片段
	}{
		{
			name: "缺少令牌",
			kv:   map[string]string{},
			want: "GATEWAY_TOKEN",
		},
		{
			name: "令牌太短",
			kv:   map[string]string{"GATEWAY_TOKEN": "short"},
			want: "太短",
		},
		{
			name: "地址缺协议",
			kv: map[string]string{
				"GATEWAY_TOKEN":    validToken(),
				"MUSICDL_BASE_URL": "music-dl:8080",
			},
			want: "http://",
		},
		{
			name: "账号只配了一半",
			kv: map[string]string{
				"GATEWAY_TOKEN":          validToken(),
				"MUSICDL_ADMIN_USERNAME": "admin",
			},
			want: "同时配置",
		},
		{
			name: "端口非法",
			kv: map[string]string{
				"GATEWAY_TOKEN": validToken(),
				"GATEWAY_PORT":  "70000",
			},
			want: "GATEWAY_PORT",
		},
		{
			name: "超时非法",
			kv: map[string]string{
				"GATEWAY_TOKEN":   validToken(),
				"MUSICDL_TIMEOUT": "10",
			},
			want: "MUSICDL_TIMEOUT",
		},
		{
			name: "阈值越界",
			kv: map[string]string{
				"GATEWAY_TOKEN":            validToken(),
				"MUSICDL_SWITCH_THRESHOLD": "1.5",
			},
			want: "MUSICDL_SWITCH_THRESHOLD",
		},
		{
			name: "日志级别非法",
			kv: map[string]string{
				"GATEWAY_TOKEN":     validToken(),
				"GATEWAY_LOG_LEVEL": "verbose",
			},
			want: "GATEWAY_LOG_LEVEL",
		},
		{
			name: "限流为负数",
			kv: map[string]string{
				"GATEWAY_TOKEN":              validToken(),
				"GATEWAY_RATE_LIMIT_PER_MIN": "-1",
			},
			want: "GATEWAY_RATE_LIMIT_PER_MIN",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadFrom(env(tc.kv))
			if err == nil {
				t.Fatal("期望报错，实际通过")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("错误信息 %q 未包含 %q", err.Error(), tc.want)
			}
		})
	}
}

func TestRedactedHidesSecrets(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{
		"GATEWAY_TOKEN":          "abcdefghijklmnopqrstuvwxyz012345",
		"MUSICDL_ADMIN_USERNAME": "admin",
		"MUSICDL_ADMIN_PASSWORD": "super-secret",
	}))
	if err != nil {
		t.Fatal(err)
	}

	joined := fmt.Sprint(cfg.Redacted()...)
	for _, secret := range []string{"super-secret", "abcdefghijklmnopqrstuvwxyz012345"} {
		if strings.Contains(joined, secret) {
			t.Errorf("脱敏后的配置里出现了敏感值 %q：%s", secret, joined)
		}
	}
}

func TestDataDir(t *testing.T) {
	cfg, err := LoadFrom(env(map[string]string{
		"GATEWAY_TOKEN":    validToken(),
		"GATEWAY_DATA_DIR": "/data/",
	}))
	if err != nil {
		t.Fatal(err)
	}
	// 末尾斜杠要清掉，否则拼路径会变成 /data//app-state。
	if cfg.DataDir != "/data" {
		t.Errorf("DataDir = %q，期望 /data", cfg.DataDir)
	}

	// 相对路径拒绝：容器里的工作目录不确定，写错地方等于没备份。
	if _, err := LoadFrom(env(map[string]string{
		"GATEWAY_TOKEN":    validToken(),
		"GATEWAY_DATA_DIR": "data",
	})); err == nil || !strings.Contains(err.Error(), "GATEWAY_DATA_DIR") {
		t.Errorf("相对路径应当报错，实际 err=%v", err)
	}

	// 不配就是关闭备份，不报错。
	cfg, err = LoadFrom(env(map[string]string{"GATEWAY_TOKEN": validToken()}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != "" {
		t.Errorf("未配置时 DataDir = %q，期望为空", cfg.DataDir)
	}
}
