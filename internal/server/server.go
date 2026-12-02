// Package server 组装路由与中间件。
//
// 阶段一只暴露三个端点（骨架 + C1 验收用）：
//   - GET /livez      容器存活探针，不鉴权
//   - GET /healthz    网关与上游状态，需令牌（App「测试连接」靠它区分 401）
//   - GET /api/version 版本信息，需令牌
//
// 其余 /api/* 在后续阶段按功能清单逐个加。
package server

import (
	"net/http"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

// Deps 是路由需要的依赖。
type Deps struct {
	Config   *config.Config
	Upstream *upstream.Client
	Version  string
	Started  time.Time
}

// New 返回装好中间件的根 handler。
func New(d Deps) http.Handler {
	requireAuth := httpx.Bearer(d.Config.Token)

	mux := http.NewServeMux()

	// 存活探针不鉴权：容器 HEALTHCHECK 拿不到业务 token，
	// 而它只需要回答"进程还在不在"。上游状态交给 /healthz。
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})

	health := &healthHandler{
		upstream: d.Upstream,
		version:  d.Version,
		started:  d.Started,
	}
	mux.Handle("GET /healthz", requireAuth(health))

	mux.Handle("GET /api/version", requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"version": d.Version,
			// 上游没有版本接口，这里如实给 null，不编造。
			"upstreamVersion": nil,
		})
	})))

	// 兜底：未匹配路径统一返回 JSON 404，客户端不必处理 HTML。
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, r, httpx.ErrNotFound)
	})

	// 顺序：requestId → 访问日志 → panic 兜底 → 路由。
	// 日志在 Recover 外层，panic 也能留下一条 500 的访问记录。
	return httpx.Chain(mux,
		httpx.RequestID,
		httpx.AccessLog,
		httpx.Recover,
	)
}
