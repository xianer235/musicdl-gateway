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
}

type healthResponse struct {
	Status        string         `json:"status"`
	Version       string         `json:"version"`
	Time          time.Time      `json:"time"`
	UptimeSeconds int64          `json:"uptimeSeconds"`
	Upstream      upstreamHealth `json:"upstream"`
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

	httpx.WriteJSON(w, http.StatusOK, healthResponse{
		Status:        status,
		Version:       h.version,
		Time:          time.Now(),
		UptimeSeconds: int64(time.Since(h.started).Seconds()),
		Upstream:      uh,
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
