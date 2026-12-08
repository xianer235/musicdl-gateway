package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/sign"
)

// playHandler 实现 B1：取播放地址。
//
// 这是让 App 摆脱 JS 音源的关键接口：App 只需把搜索结果里的
// source/id/extra 原样交给网关，网关负责预检、换源并返回自己的流地址。
// 上游地址永远不出网关（F4）。
type playHandler struct {
	resolver  *resolver
	signer    *sign.Signer
	streamTTL time.Duration
	failures  *failureStore // B4 短期黑名单，可为 nil
	autoSave  *autoSaver    // C7 点播自动入库，可为 nil（默认关）
	probes    *probeCache   // 批量探测结论，可为 nil
}

// jsonGetter 是 *upstream.Client 已有方法的子集，抽出来便于单测注入假上游。
type jsonGetter interface {
	GetJSON(ctx context.Context, p string, q url.Values, v any) error
}

// inspectResult 对应上游 GET /music/inspect 的 JSON。
type inspectResult struct {
	Valid        bool   `json:"valid"`
	Status       string `json:"status"`
	URL          string `json:"url"`
	Size         string `json:"size"`
	Bitrate      string `json:"bitrate"`
	PreviewOnly  bool   `json:"preview_only"`
	Retryable    bool   `json:"retryable"`
	Reason       string `json:"reason"`
	RetryAfterMS int64  `json:"retry_after_ms"`
}

// switchResult 对应上游 GET /music/switch_source。
type switchResult struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Artist   string         `json:"artist"`
	Album    string         `json:"album"`
	Duration int            `json:"duration"`
	Source   string         `json:"source"`
	Cover    string         `json:"cover"`
	Extra    map[string]any `json:"extra"`
	Score    float64        `json:"score"`
}

type playParams struct {
	Source   string
	ID       string
	Name     string
	Artist   string
	Album    string
	Duration int
	Cover    string
	Extra    string
}

// ServeHTTP 是 GET /api/play/{source}/{id}
func (h *playHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := playParams{
		Source: r.PathValue("source"),
		ID:     r.PathValue("id"),
		Name:   r.URL.Query().Get("name"),
		Artist: r.URL.Query().Get("artist"),
		Album:  r.URL.Query().Get("album"),
		Cover:  r.URL.Query().Get("cover"),
		Extra:  r.URL.Query().Get("extra"),
	}
	if d := r.URL.Query().Get("duration"); d != "" {
		p.Duration, _ = strconv.Atoi(d)
	}
	if p.Source == "" || p.ID == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(errors.New("缺少 source 或 id")))
		return
	}

	// B4 黑名单：24 小时内失败过的曲目直接拒绝，省掉上游 1~4 秒的无效等待。
	if h.failures != nil && h.failures.blocked(p.Source, p.ID) {
		httpx.WriteError(w, r, httpx.ErrUpstreamUnplayable.Wrap(errors.New("曲目在短期失败名单中")))
		return
	}

	// 列表页刚探测过的曲目直接用结论：能播的立刻给地址，没源的立刻拒绝。
	// 这是「列表预先标记」真正省时间的地方——用户点下去不用再等一次预检。
	if h.probes != nil {
		if entry, ok := h.probes.get(p.Source, p.ID); ok {
			if entry.State == probeDead {
				httpx.WriteError(w, r, httpx.ErrUpstreamUnplayable.Wrap(errors.New("探测确认无可播放音源")))
				return
			}
			if entry.State == probeOK && entry.Playable != nil {
				// 缓存里的参数可能来自换源（另一个平台的 id），必须整份用它。
				h.respond(w, r, *entry.Playable, entry.Inspect, entry.SwitchedFrom)
				return
			}
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	res, err := h.resolver.resolve(ctx, p)
	if err != nil {
		// 只有「确定没音源」才拉黑。上游超时、断网属于临时故障，
		// 记进 24 小时黑名单会让用户当天再也播不了这首歌。
		if h.failures != nil && isUnplayable(err) {
			h.failures.add(p.Source, p.ID)
		}
		httpx.WriteError(w, r, err)
		return
	}

	h.respond(w, r, res.params, res.inspect, res.switchedFrom)
}

// respond 生成签名后的流地址并写响应。
//
// 拆出来是为了让「探过缓存」和「现场解析」两条路径返回完全一样的结构，
// App 不需要知道这个地址是刚解析的还是从缓存里拿的。
func (h *playHandler) respond(
	w http.ResponseWriter,
	r *http.Request,
	p playParams,
	ins inspectResult,
	switchedFrom string,
) {
	expires := time.Now().Add(h.streamTTL)
	token, err := h.signer.Sign(streamClaims{
		Source: p.Source,
		ID:     p.ID,
		Name:   p.Name,
		Artist: p.Artist,
		Album:  p.Album,
		Cover:  p.Cover,
		Extra:  p.Extra,
		Exp:    expires.Unix(),
	})
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInternal.Wrap(err))
		return
	}
	streamPath := "/api/stream/" + token

	// 本地曲目的封面必须按 id 取：上游给的地址是相对路径或内网地址，
	// 走 /api/cover?url= 一定被拒（详见 localCoverPath 的说明）。
	cover := coverPath(p.Cover)
	if p.Source == "local" {
		cover = localCoverPath(p.ID, p.Cover)
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"url":          absoluteURL(r, streamPath),
		"path":         streamPath,
		"expiresAt":    expires.UTC().Format(time.RFC3339),
		"bitrate":      ins.Bitrate,
		"previewOnly":  ins.PreviewOnly,
		"switchedFrom": switchedFrom,
		"song": map[string]any{
			"id":     p.ID,
			"source": p.Source,
			"title":  p.Name,
			"artist": p.Artist,
			"album":  p.Album,
			"cover":  cover,
		},
	})

	// 播放地址已经返回，自动入库放到后台：入队再慢、再失败都不影响这次播放。
	// 只有客户端显式带了 autoSave=1 才入库 —— 开关在 App 设置里，服务端
	// 不再有「全局强制入库」的配置。
	if h.autoSave != nil && autoSaveRequested(r) {
		h.autoSave.trigger(httpx.GetRequestID(r.Context()), p)
	}
}

// autoSaveRequested 判断这次点播是否要顺手存到 NAS。
//
// 只认 `1` / `true`（不区分大小写），其它值一律当关闭：宁可少存一首，
// 也不要因为一个拼错的参数把整库塞满。
func autoSaveRequested(r *http.Request) bool {
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("autoSave"))) {
	case "1", "true":
		return true
	default:
		return false
	}
}
