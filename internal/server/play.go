package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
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
	client    jsonGetter
	signer    *sign.Signer
	streamTTL time.Duration
	threshold float64
	switchTo  []string      // 换源候选平台，按优先级
	failures  *failureStore // B4 短期黑名单，可为 nil
	autoSave  *autoSaver    // C7 点播自动入库，可为 nil（默认关）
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
		httpx.WriteError(w, r, httpx.ErrUpstreamUnplayable.Wrap(fmt.Errorf("曲目在短期失败名单中")))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	current := p
	inspect, err := h.inspect(ctx, current)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	switchedFrom := ""
	if !inspect.Valid {
		// 预检失败：并发问候选源，取 score 达标的最高分。
		best, sourceName, switchErr := h.bestSwitch(ctx, current)
		if switchErr != nil {
			if h.failures != nil {
				h.failures.add(p.Source, p.ID)
			}
			httpx.WriteError(w, r, switchErr)
			return
		}
		current = best
		switchedFrom = p.Source
		_ = sourceName
		// 换源后重新预检一次，确保新地址真的可播。
		inspect, err = h.inspect(ctx, current)
		if err != nil || !inspect.Valid {
			if h.failures != nil {
				h.failures.add(p.Source, p.ID)
			}
			httpx.WriteError(w, r, httpx.ErrUpstreamUnplayable.Wrap(fmt.Errorf("换源后预检仍失败")))
			return
		}
	}

	expires := time.Now().Add(h.streamTTL)
	token, err := h.signer.Sign(streamClaims{
		Source: current.Source,
		ID:     current.ID,
		Name:   current.Name,
		Artist: current.Artist,
		Album:  current.Album,
		Cover:  current.Cover,
		Extra:  current.Extra,
		Exp:    expires.Unix(),
	})
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInternal.Wrap(err))
		return
	}
	streamPath := "/api/stream/" + token

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"url":          absoluteURL(r, streamPath),
		"path":         streamPath,
		"expiresAt":    expires.UTC().Format(time.RFC3339),
		"bitrate":      inspect.Bitrate,
		"previewOnly":  inspect.PreviewOnly,
		"switchedFrom": switchedFrom,
		"song": map[string]any{
			"id":     current.ID,
			"source": current.Source,
			"title":  current.Name,
			"artist": current.Artist,
			"album":  current.Album,
			"cover":  coverPath(current.Cover),
		},
	})

	// 播放地址已经返回，自动入库放到后台：入队再慢、再失败都不影响这次播放。
	if h.autoSave != nil {
		h.autoSave.trigger(httpx.GetRequestID(r.Context()), current)
	}
}

func (h *playHandler) inspect(ctx context.Context, p playParams) (inspectResult, error) {
	q := url.Values{}
	q.Set("id", p.ID)
	q.Set("source", p.Source)
	q.Set("name", p.Name)
	q.Set("artist", p.Artist)
	q.Set("duration", strconv.Itoa(p.Duration))
	q.Set("extra", p.Extra)

	var out inspectResult
	err := h.client.GetJSON(ctx, "/music/inspect", q, &out)
	if err != nil {
		return out, err
	}
	return out, nil
}

// bestSwitch 并发询问候选平台，返回 score 达标的最高分。
func (h *playHandler) bestSwitch(ctx context.Context, p playParams) (playParams, string, error) {
	type candidate struct {
		params playParams
		score  float64
		name   string
	}
	ch := make(chan candidate, len(h.switchTo))
	var wg sync.WaitGroup

	for _, target := range h.switchTo {
		if strings.EqualFold(target, p.Source) {
			continue
		}
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			q := url.Values{}
			q.Set("name", p.Name)
			q.Set("artist", p.Artist)
			q.Set("source", p.Source)
			q.Set("target", target)
			q.Set("duration", strconv.Itoa(p.Duration))
			var out switchResult
			if err := h.client.GetJSON(ctx, "/music/switch_source", q, &out); err != nil {
				return
			}
			if out.Score < h.threshold || out.ID == "" {
				return
			}
			extraJSON := ""
			if len(out.Extra) > 0 {
				if b, err := json.Marshal(out.Extra); err == nil {
					extraJSON = string(b)
				}
			}
			ch <- candidate{
				params: playParams{
					Source:   out.Source,
					ID:       out.ID,
					Name:     out.Name,
					Artist:   out.Artist,
					Album:    out.Album,
					Duration: out.Duration,
					Cover:    out.Cover,
					Extra:    extraJSON,
				},
				score: out.Score,
				name:  target,
			}
		}(target)
	}
	go func() { wg.Wait(); close(ch) }()

	var best candidate
	found := false
	for c := range ch {
		if !found || c.score > best.score {
			best = c
			found = true
		}
	}
	if !found {
		return p, "", httpx.ErrUpstreamUnplayable.Wrap(fmt.Errorf("候选源均未达到分数阈值 %.2f", h.threshold))
	}
	return best.params, best.name, nil
}
