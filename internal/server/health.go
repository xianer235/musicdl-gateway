package server

import (
	"context"
	"net/http"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

// healthHandler 实现 GET /healthz。
//
// 设计取舍：无论上游是否正常都返回 HTTP 200，健康状态放在 body 的 status 字段。
//
// 原因：App 的「测试连接」要靠状态码区分三类失败——
// 401 令牌错、200 但 status=degraded 网关通而上游不通、压根连不上是地址填错。
// 如果这里用 503，App 会把"上游挂了"和"网关挂了"混成一个错误。
// 运维侧看 body 里的 status 字段一样能判断，且 curl 一条命令就能读出全部信息。
type healthHandler struct {
	upstream *upstream.Client
	version  string
	started  time.Time
	// storage 是 App 备份目录的 handler，用它自查「备份到底能不能存」。
	// 可为 nil（单元测试里只关心上游时）。
	storage *appStateHandler
}

type healthResponse struct {
	Status        string         `json:"status"`
	Version       string         `json:"version"`
	Time          time.Time      `json:"time"`
	UptimeSeconds int64          `json:"uptimeSeconds"`
	Upstream      upstreamHealth `json:"upstream"`
	// Storage 回答「歌单备份能存在哪、现在能不能写」。
	// 备份失败时 App 靠它区分「没配目录」和「目录写不进」。
	Storage *appStateStatus `json:"storage,omitempty"`
}

type upstreamHealth struct {
	Reachable  bool           `json:"reachable"`
	StatusCode int            `json:"statusCode,omitempty"`
	LatencyMs  int64          `json:"latencyMs"`
	Version    *string        `json:"version"`
	Reason     string         `json:"reason,omitempty"`
	Auth       upstream.State `json:"auth"`
}

func (h *healthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 探测给 3 秒上限：健康检查不能比业务请求还慢。
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	probe := h.upstream.Probe(ctx)
	auth := h.upstream.Session().State()

	uh := upstreamHealth{
		Reachable: probe.Reachable,
		LatencyMs: probe.Latency.Milliseconds(),
		Auth:      auth,
		Version:   nil,
	}
	if probe.Reachable {
		uh.StatusCode = probe.StatusCode
	} else {
		uh.Reason = reasonOf(probe.Err)
	}

	status := "ok"
	switch {
	case !probe.Reachable:
		status = "degraded"
	case !auth.Configured:
		// 网关本身没问题，但下载能力不可用，如实降级。
		status = "degraded"
	case !auth.Valid:
		status = "degraded"
	}

	// 备份目录状态不算进 status：存不了备份不影响听歌，
	// 但 App 要能看到「为什么备份失败」，所以单独一段报出来。
	var storage *appStateStatus
	if h.storage != nil {
		value := h.storage.status()
		storage = &value
	}

	httpx.WriteJSON(w, http.StatusOK, healthResponse{
		Status:        status,
		Version:       h.version,
		Time:          time.Now(),
		UptimeSeconds: int64(time.Since(h.started).Seconds()),
		Upstream:      uh,
		Storage:       storage,
	})
}

// reasonOf 只返回分类，不回传原始错误。
// 原始错误里带完整上游地址（url.Error），会违反 F4「不泄漏上游」。
func reasonOf(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := httpx.As(err); ok {
		return e.Code
	}
	return httpx.CodeUpstreamUnreachable
}
