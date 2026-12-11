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
	coverSigner := sign.NewCoverSigner(d.Config.Token)

	mux := http.NewServeMux()

	// 存活探针不鉴权：容器 HEALTHCHECK 拿不到业务 token，
	// 而它只需要回答"进程还在不在"。上游状态交给 /healthz。
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})

	// App 备份的落盘位置。这里先建出来给 /healthz 用（它会自查目录是否可写），
	// 下面的 /api/app-state 复用同一个 handler，状态缓存和写锁都是同一份。
	appState := &appStateHandler{dir: d.Config.DataDir}

	health := &healthHandler{
		upstream: d.Upstream,
		version:  d.Version,
		started:  d.Started,
		storage:  appState,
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
	// 在线匹配（封面/歌词兜底）复用同一个整库缓存：它要按 id 反查歌名+歌手。
	// 只在播放链路里用到，不参与列表，所以不会拖慢翻页。
	onlineMatcher := newMatcher(d.Upstream, lib.lib)
	// D1 本地库列表、B1 取播放地址：都要 Bearer 令牌。
	mux.Handle("GET /api/library/tracks", requireAuth(lib))
	mux.Handle("GET /api/play/local/{id}", requireAuth(http.HandlerFunc(lib.servePlay)))
	// 删除 NAS 上的曲目：写操作，必须带 Bearer；只认曲库里已有的 id。
	mux.Handle("DELETE /api/library/tracks/{id}", requireAuth(&libraryDeleteHandler{
		lib:    lib.lib,
		client: d.Upstream,
	}))

	// B2 音频流：**故意不套 Bearer**。令牌在 URL 里自带签名与有效期，
	// 播放器（iOS AVPlayer）不必设置请求头就能播。
	mux.Handle("GET /api/stream/{token}", &streamHandler{client: d.Upstream, signer: signer})

	// D3 封面代理：**不套 Bearer**，鉴权在 handler 内完成。
	// 播放页与锁屏卡由系统播放器直接加载封面，带不了 Authorization 头；
	// 因此除 Bearer 外还接受 URL 里的签名 tk（App 用同一规则计算）。
	// 封面地址来自 /api/library 的返回，签名保证只有拿到令牌的客户端才能拼出。
	mux.Handle("GET /api/cover", &coverHandler{
		client:  d.Upstream,
		token:   d.Config.Token,
		signer:  coverSigner,
		library: lib.lib,
		matcher: onlineMatcher,
	})

	// A 探索接口（HTML → JSON），全部要 Bearer。
	// 上游 /music/search 自身会并发多源并做部分成功，网关不重复造并发。
	ex := &exploreHandler{client: d.Upstream}
	mux.Handle("GET /api/search", requireAuth(http.HandlerFunc(ex.search)))
	mux.Handle("GET /api/toplists", requireAuth(http.HandlerFunc(ex.toplists)))
	mux.Handle("GET /api/toplists/{source}/{id}", requireAuth(http.HandlerFunc(ex.toplistSongs)))
	mux.Handle("GET /api/playlists/{source}/{id}", requireAuth(http.HandlerFunc(ex.playlist)))
	mux.Handle("GET /api/albums/{source}/{id}", requireAuth(http.HandlerFunc(ex.album)))
	mux.Handle("GET /api/recommend", requireAuth(http.HandlerFunc(ex.recommend)))
	mux.Handle("GET /api/user-playlists", requireAuth(http.HandlerFunc(ex.userPlaylists)))
	mux.Handle("GET /api/playlist-categories", requireAuth(http.HandlerFunc(ex.playlistCategories)))
	mux.Handle("GET /api/category-playlists", requireAuth(http.HandlerFunc(ex.categoryPlaylists)))

	// 内置自检页：不鉴权（页面本身不含数据），令牌在页面里填。
	mux.Handle("GET /player", playerHandler())

	// 兜底：未匹配路径统一返回 JSON 404，客户端不必处理 HTML。
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, r, httpx.ErrNotFound)
	})

	// B1 取播放地址：所有平台（不只 local）的播放都走这里，
	// App 因此不再需要 JS 音源脚本。换源候选与阈值由配置注入。
	downloads := &downloadsHandler{client: d.Upstream}
	failures := newFailureStore(24 * time.Hour)
	// 播放与批量探测共用同一个 resolver：探测结论必须等于播放结果，
	// 否则列表标着能播、点下去却失败，比不标更糟。
	res := &resolver{
		client:    d.Upstream,
		threshold: d.Config.SwitchThreshold,
		switchTo:  []string{"netease", "qq", "kugou", "kuwo", "migu"},
	}
	probes := newProbeCache(probeOKTTL, probeDeadTTL)
	play := &playHandler{
		resolver:  res,
		signer:    signer,
		streamTTL: streamTTL,
		failures:  failures,
		probes:    probes,
		// C7：点播成功后异步入队。是否真的入库由**客户端每次播放时**
		// 传的 autoSave=1 决定（App 设置里的开关），不再看服务端环境变量。
		autoSave: newAutoSaver(downloads),
	}
	mux.Handle("GET /api/play/{source}/{id}", requireAuth(play))

	// App 自己的数据备份（歌单）：本地是真相，这里只做异地存一份。
	// handler 在文件开头就建好了（/healthz 要用它自查目录），这里直接复用。
	// 没配 GATEWAY_DATA_DIR 时返回 503 + 明确的处理办法，不静默丢数据。
	mux.Handle("GET /api/app-state/{name}", requireAuth(http.HandlerFunc(appState.get)))
	mux.Handle("PUT /api/app-state/{name}", requireAuth(http.HandlerFunc(appState.put)))

	// B3 歌词 / B4 失败上报。	// 歌词带上 library + matcher：本地曲目没有内嵌/同名歌词时按歌名在线补一份。
	mux.Handle("GET /api/lyric/{source}/{id}", requireAuth(&lyricHandler{
		client:  d.Upstream,
		library: lib.lib,
		matcher: onlineMatcher,
	}))
	mux.Handle("POST /api/play-feedback", requireAuth(&feedbackHandler{store: failures}))

	// B2 批量可播性探测：给列表页预先标记「无可播放源」，播放时直接跳过。
	// 结论同时写进 probes 缓存，/api/play 命中就能免掉一次 1~4 秒预检。
	mux.Handle("POST /api/tracks/probe", requireAuth(&probeHandler{resolver: res, cache: probes}))

	// C2/C3/C4/C5 存到 NAS 的入队、队列与操作。
	mux.Handle("POST /api/downloads", requireAuth(http.HandlerFunc(downloads.enqueue)))
	mux.Handle("POST /api/downloads/container", requireAuth(http.HandlerFunc(downloads.container)))
	mux.Handle("GET /api/downloads", requireAuth(http.HandlerFunc(downloads.list)))
	// C6 下载历史：上游 /music/api/downloads/records，归一化后返回。
	mux.Handle("GET /api/downloads/history", requireAuth(http.HandlerFunc(downloads.history)))
	mux.Handle("POST /api/downloads/{id}/{action}", requireAuth(http.HandlerFunc(downloads.action)))
	mux.Handle("DELETE /api/downloads/{id}", requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("action", "delete")
		downloads.action(w, r)
	})))

	// D2 集合 / D4 刷新库 / G2 解析自检。
	collections := &collectionsHandler{client: d.Upstream}
	mux.Handle("GET /api/library/collections", requireAuth(http.HandlerFunc(collections.list)))
	mux.Handle("GET /api/library/collections/{id}/songs", requireAuth(http.HandlerFunc(collections.songs)))
	// 歌单写接口：App 把本地歌单的在线曲目镜像到 music-dl，电脑网页端才看得到。
	collectionWrites := &collectionWriteHandler{client: d.Upstream}
	mux.Handle("POST /api/library/collections", requireAuth(http.HandlerFunc(collectionWrites.create)))
	mux.Handle("PUT /api/library/collections/{id}", requireAuth(http.HandlerFunc(collectionWrites.rename)))
	mux.Handle("DELETE /api/library/collections/{id}", requireAuth(http.HandlerFunc(collectionWrites.delete)))
	mux.Handle("POST /api/library/collections/{id}/songs", requireAuth(http.HandlerFunc(collectionWrites.addSongs)))
	mux.Handle("DELETE /api/library/collections/{id}/songs", requireAuth(http.HandlerFunc(collectionWrites.removeSongs)))
	mux.Handle("POST /api/library/refresh", requireAuth(&refreshHandler{client: d.Upstream}))
	mux.Handle("GET /api/selfcheck", requireAuth(&selfcheckHandler{client: d.Upstream, explore: ex}))

	// 顺序：requestId → 访问日志 → panic 兜底 → 限流 → 路由。
	// 限流放在 Recover 内层：被拒的请求也走统一错误体；
	// /api/cover、/api/stream、/livez、/player 由限流器内部豁免。
	return httpx.Chain(mux,
		httpx.RequestID,
		httpx.AccessLog,
		httpx.Recover,
		httpx.RateLimit(d.Config.RateLimitPerMin),
	)
}
