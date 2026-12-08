// Package config 从环境变量加载网关配置。
//
// 约定（见 03-技术方案.md §3）：
//   - 全部配置走环境变量，不读配置文件、不落磁盘；
//   - MUSICDL_BASE_URL 有默认值 http://music-dl:8080（同 compose 的服务名），允许覆盖；
//   - 管理员账号密码只存在于本进程的环境变量里，既不下发给客户端，也不写进日志。
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config 是网关的全部运行参数。
type Config struct {
	// 监听地址，由 GATEWAY_PORT 拼出。
	ListenAddr string

	// 上游 music-dl。
	BaseURL         *url.URL
	AdminUsername   string
	AdminPassword   string
	UpstreamTimeout time.Duration
	// SwitchThreshold 是 B1 换源的分数阈值，阶段一不生效，先读进来占位。
	SwitchThreshold float64

	// 网关对外令牌。
	Token string

	// RateLimitPerMin 是「客户端 IP + 令牌」的每分钟请求上限，0 表示关闭。
	RateLimitPerMin int

	LogLevel        slog.Level
	ShutdownTimeout time.Duration

	// DataDir 是网关自己的数据目录（存 App 备份），空表示未开启。
	// 只接受显式配置：容器里默认路径能写、但容器一重建就丢，
	// 那种「看起来存上了、其实没了」比直接报错更难发现。
	DataDir string
}

// HasUpstreamCredentials 表示是否配置了上游管理员账号。
// 没配也能启动：容器能起来，/healthz 会如实报"未配置"，写操作返回 503。
// 这样运维一眼能看出"缺配置"，而不是面对一个反复重启的容器。
func (c *Config) HasUpstreamCredentials() bool {
	return c.AdminUsername != "" && c.AdminPassword != ""
}

const (
	defaultBaseURL    = "http://music-dl:8080"
	defaultPort       = 8080
	defaultTimeout    = 10 * time.Second
	defaultThresh     = 0.75
	defaultRatePerMin = 120
	minTokenLength    = 16
)

// Load 读取真实环境变量。
func Load() (*Config, error) {
	return LoadFrom(os.Getenv)
}

// LoadFrom 便于测试注入。get 的行为与 os.Getenv 一致：不存在时返回空串。
func LoadFrom(get func(string) string) (*Config, error) {
	cfg := &Config{
		UpstreamTimeout: defaultTimeout,
		SwitchThreshold: defaultThresh,
		RateLimitPerMin: defaultRatePerMin,
		LogLevel:        slog.LevelInfo,
		ShutdownTimeout: 10 * time.Second,
	}

	// --- 上游地址 ---
	rawBase := strings.TrimSpace(get("MUSICDL_BASE_URL"))
	if rawBase == "" {
		rawBase = defaultBaseURL
	}
	base, err := url.Parse(rawBase)
	if err != nil {
		return nil, fmt.Errorf("MUSICDL_BASE_URL 不是合法 URL（当前 %q）：%w", rawBase, err)
	}
	if base.Scheme != "http" && base.Scheme != "https" {
		return nil, fmt.Errorf("MUSICDL_BASE_URL 必须以 http:// 或 https:// 开头（当前 %q）", rawBase)
	}
	if base.Host == "" {
		return nil, fmt.Errorf("MUSICDL_BASE_URL 缺少主机名（当前 %q）", rawBase)
	}
	// 统一去掉末尾斜杠，后续拼接路径时不会出现 http://h//music/login。
	base.Path = strings.TrimRight(base.Path, "/")
	cfg.BaseURL = base

	// --- 上游管理员账号 ---
	cfg.AdminUsername = strings.TrimSpace(get("MUSICDL_ADMIN_USERNAME"))
	cfg.AdminPassword = get("MUSICDL_ADMIN_PASSWORD") // 密码不 Trim，空格可能是密码的一部分
	if (cfg.AdminUsername == "") != (cfg.AdminPassword == "") {
		return nil, fmt.Errorf("MUSICDL_ADMIN_USERNAME 与 MUSICDL_ADMIN_PASSWORD 必须同时配置（现在只配了其中一个）")
	}

	// --- 网关令牌 ---
	cfg.Token = strings.TrimSpace(get("GATEWAY_TOKEN"))
	if cfg.Token == "" {
		return nil, fmt.Errorf("缺少 GATEWAY_TOKEN。生成方式：openssl rand -hex 32")
	}
	if len(cfg.Token) < minTokenLength {
		return nil, fmt.Errorf("GATEWAY_TOKEN 太短（%d 字符，至少 %d）。建议 openssl rand -hex 32", len(cfg.Token), minTokenLength)
	}

	// --- 监听端口 ---
	rawPort := strings.TrimSpace(get("GATEWAY_PORT"))
	if rawPort == "" {
		cfg.ListenAddr = fmt.Sprintf(":%d", defaultPort)
	} else {
		port, err := strconv.Atoi(rawPort)
		if err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("GATEWAY_PORT 必须是 1-65535 的整数（当前 %q）", rawPort)
		}
		cfg.ListenAddr = fmt.Sprintf(":%d", port)
	}

	// --- 可选：上游超时 ---
	if raw := strings.TrimSpace(get("MUSICDL_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return nil, fmt.Errorf("MUSICDL_TIMEOUT 需要 Go 时长格式，例如 10s / 500ms（当前 %q）", raw)
		}
		if d <= 0 {
			return nil, fmt.Errorf("MUSICDL_TIMEOUT 必须大于 0（当前 %q）", raw)
		}
		cfg.UpstreamTimeout = d
	}

	// --- 可选：换源阈值 ---
	if raw := strings.TrimSpace(get("MUSICDL_SWITCH_THRESHOLD")); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f < 0 || f > 1 {
			return nil, fmt.Errorf("MUSICDL_SWITCH_THRESHOLD 必须是 0-1 之间的小数（当前 %q）", raw)
		}
		cfg.SwitchThreshold = f
	}

	// --- 可选：限流 ---
	if raw := strings.TrimSpace(get("GATEWAY_RATE_LIMIT_PER_MIN")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("GATEWAY_RATE_LIMIT_PER_MIN 必须是不小于 0 的整数（0 表示关闭，当前 %q）", raw)
		}
		cfg.RateLimitPerMin = n
	}

	// --- 可选：日志级别 ---
	if raw := strings.TrimSpace(get("GATEWAY_LOG_LEVEL")); raw != "" {
		lvl, err := parseLevel(raw)
		if err != nil {
			return nil, err
		}
		cfg.LogLevel = lvl
	}

	// --- 可选：数据目录（App 备份） ---
	if raw := strings.TrimSpace(get("GATEWAY_DATA_DIR")); raw != "" {
		if !filepath.IsAbs(raw) {
			return nil, fmt.Errorf("GATEWAY_DATA_DIR 必须是绝对路径（当前 %q），例如 /data", raw)
		}
		cfg.DataDir = filepath.Clean(raw)
	}

	return cfg, nil
}

func parseLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(raw) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("GATEWAY_LOG_LEVEL 只能是 debug/info/warn/error（当前 %q）", raw)
	}
}

// Redacted 返回可安全写进日志的配置摘要：账号名打码，密码与令牌不出现。
func (c *Config) Redacted() []any {
	return []any{
		"listen", c.ListenAddr,
		"upstream", c.BaseURL.String(),
		"upstreamUser", mask(c.AdminUsername),
		"tokenLen", len(c.Token),
		"timeout", c.UpstreamTimeout.String(),
		"ratePerMin", c.RateLimitPerMin,
		"dataDir", redactPath(c.DataDir),
	}
}

// redactPath 只报「开没开」，不把宿主路径写进日志。
func redactPath(path string) string {
	if path == "" {
		return "(未开启)"
	}
	return "已配置"
}

func mask(s string) string {
	if s == "" {
		return "(未配置)"
	}
	r := []rune(s)
	if len(r) <= 2 {
		return strings.Repeat("*", len(r))
	}
	return string(r[:1]) + strings.Repeat("*", len(r)-2) + string(r[len(r)-1:])
}
