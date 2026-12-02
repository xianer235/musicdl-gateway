// Command gateway 是 music-dl 的聚合网关：
// App 只与它通信，由它维护上游登录态并把上游的 HTML/JSON 转成统一 JSON。
//
// 阶段一范围：配置加载、结构化日志、统一错误体、/livez、/healthz、C1 登录态维护。
// 部署形态：与 music-dl 同一个 docker compose，通过服务名 http://music-dl:8080 访问上游。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	// 把时区数据库编进二进制。运行镜像是 alpine，不装 tzdata 包
	// （那个包约 3MB），靠这一行让 TZ=Asia/Shanghai 生效，日志时间才是本地时间。
	_ "time/tzdata"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/server"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

// version 通过 -ldflags "-X main.version=..." 注入，默认 dev。
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "启动失败: "+err.Error())
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// JSON lines 日志：容器里一行一条，方便 grep 与采集。
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))
	// httpx / upstream 里的日志走默认 logger，这里统一设置一次。
	slog.SetDefault(logger)

	started := time.Now()
	logger.Info("网关启动", append([]any{"version", version}, cfg.Redacted()...)...)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := upstream.NewClient(cfg)

	// 后台登录：失败不阻止进程启动，healthz 会显示 degraded，等上游就绪后自动恢复。
	go client.Session().Bootstrap(ctx)

	handler := server.New(server.Deps{
		Config:   cfg,
		Upstream: client,
		Version:  version,
		Started:  started,
	})

	srv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: handler,
		// 只限制读请求头的时间，防止慢速攻击。
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 不设 WriteTimeout：后续 B2 音频流是长连接，设了会在播放中途被掐断。
		// 单次请求的超时由各 handler 的 context 控制。
	}

	srvErr := make(chan error, 1)
	go func() {
		logger.Info("开始监听", "addr", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
		close(srvErr)
	}()

	select {
	case err := <-srvErr:
		if err != nil {
			return fmt.Errorf("监听 %s 失败: %w", cfg.ListenAddr, err)
		}
	case <-ctx.Done():
		logger.Info("收到退出信号，停止接收新请求")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("优雅关闭超时，强制退出", "err", err.Error())
	}
	logger.Info("已退出")
	return nil
}
