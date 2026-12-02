// Package server 组装路由与中间件。
//
// 端点分两类：
//   - 不需要令牌：GET /livez（容器探针）、GET /api/stream/{token}（URL 自带签名）、
//     GET /player（内置自检页，页面本身不含数据）
//   - 需要 Bearer 令牌：其余全部，包括 /healthz、/api/version、/api/library/*
//
// 其余 /api/* 在后续阶段按功能清单逐个加。
package server

import (
	"net/http"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/sign"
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
	signer := sign.NewSigner(d.Config.Token)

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

	lib := &libraryHandler{
		lib:       NewLibrary(d.Upstream),
		signer:    signer,
		streamTTL: streamTTL,
	}
	// D1 本地库列表、B1 取播放地址：都要 Bearer 令牌。
	mux.Handle("GET /api/library/tracks", requireAuth(lib))
	mux.Handle("GET /api/play/local/{id}", requireAuth(http.HandlerFunc(lib.servePlay)))

	// B2 音频流：**故意不套 Bearer**。令牌在 URL 里自带签名与有效期，
	// 播放器（iOS AVPlayer）不必设置请求头就能播。
	mux.Handle("GET /api/stream/{token}", &streamHandler{client: d.Upstream, signer: signer})

	// D3 封面代理：要 Bearer。封面地址来自 /api/library 的返回，
	// 只暴露给已认证客户端，避免被外部当免费图床。
	mux.Handle("GET /api/cover", requireAuth(&coverHandler{client: d.Upstream}))

	// 内置自检页：不鉴权（页面本身不含数据），令牌在页面里填。
	mux.Handle("GET /player", playerHandler())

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
