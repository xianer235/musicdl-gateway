package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/parse"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

// collectionsHandler 实现 D2：GET /api/library/collections 与 /{id}/songs
//
// 只读透传，不暴露上游的写接口（功能清单 D2 明确"不做写操作"）。
type collectionsHandler struct {
	client jsonGetter
}

// CollectionDTO 是对 App 的歌单形状。
type CollectionDTO struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Cover       string `json:"cover,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Source      string `json:"source,omitempty"`
	TrackCount  int    `json:"trackCount"`
	CreatedAt   string `json:"createdAt,omitempty"`
}

func (h *collectionsHandler) list(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var raw []struct {
		ID          any    `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Cover       string `json:"cover"`
		Kind        string `json:"kind"`
		Source      string `json:"source"`
		TrackCount  int    `json:"track_count"`
		CreatedAt   string `json:"created_at"`
	}
	if err := h.client.GetJSON(ctx, "/music/collections", url.Values{}, &raw); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	out := make([]CollectionDTO, 0, len(raw))
	for _, c := range raw {
		out = append(out, CollectionDTO{
			ID:          toStringAny(c.ID),
			Name:        c.Name,
			Description: c.Description,
			Cover:       coverPath(c.Cover),
			Kind:        c.Kind,
			Source:      c.Source,
			TrackCount:  c.TrackCount,
			CreatedAt:   c.CreatedAt,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"collections": out})
}

func (h *collectionsHandler) songs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少歌单 id")))
		return
	}
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("歌单 id 必须是数字")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var raw []struct {
		ID       string         `json:"id"`
		Source   string         `json:"source"`
		Name     string         `json:"name"`
		Artist   string         `json:"artist"`
		Album    string         `json:"album"`
		Cover    string         `json:"cover"`
		Duration int            `json:"duration"`
		Extra    map[string]any `json:"extra"`
	}
	if err := h.client.GetJSON(ctx, "/music/collections/"+url.PathEscape(id)+"/songs", url.Values{}, &raw); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	type item struct {
		ID       string         `json:"id"`
		Source   string         `json:"source"`
		Title    string         `json:"title"`
		Artist   string         `json:"artist"`
		Album    string         `json:"album"`
		Cover    string         `json:"cover"`
		Duration int            `json:"duration"`
		Extra    map[string]any `json:"extra,omitempty"`
	}
	out := make([]item, 0, len(raw))
	for _, s := range raw {
		cover := coverPath(s.Cover)
		// 本地曲目上游常常不给 cover，回落成按 id 取内嵌封面。
		// 在线曲目不能走这条路（id 不在本地库里，必然 404）。
		if cover == "" && strings.EqualFold(s.Source, "local") {
			cover = localCoverPath(s.ID, "")
		}
		out = append(out, item{
			ID: s.ID, Source: s.Source, Title: s.Name, Artist: s.Artist,
			Album: s.Album, Cover: cover, Duration: s.Duration, Extra: s.Extra,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"songs": out})
}

// refreshHandler 实现 D4：POST /api/library/refresh
// 上游 /music/local_music/reindex 是异步任务，返回 {status:"started"}。
type refreshHandler struct{ client jsonPostClient }

func (h *refreshHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var out map[string]any
	if err := h.client.PostJSON(ctx, "/music/local_music/reindex", nil, &out); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"status": "started",
		"hint":   "重新扫描已开始，稍后刷新曲目列表即可看到新歌",
	})
}

// selfcheckHandler 实现 G2：GET /api/selfcheck
//
// 核心价值：上游改版当天就能发现，而不是等用户报"搜不到歌"。
// 每个用例独立执行，一个失败不影响其他。
type selfcheckHandler struct {
	client  *upstream.Client
	explore *exploreHandler
}

type checkResult struct {
	Name    string `json:"name"`
	Pass    bool   `json:"pass"`
	Detail  string `json:"detail"`
	Failure string `json:"failure,omitempty"` // request | structure
}

func (h *selfcheckHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	results := make([]checkResult, 0, 3)

	// 用例 1：搜索"周杰伦"至少 20 条且字段齐全。
	func() {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		q := url.Values{}
		q.Set("q", "周杰伦")
		q.Set("type", "song")
		q.Set("page_size", "20")
		html, err := h.explore.fetchHTML(ctx, "/music/search", q)
		if err != nil {
			results = append(results, checkResult{Name: "搜索", Pass: false, Detail: "请求失败", Failure: "request"})
			return
		}
		songs, err := parse.SongsStrict(html, nil)
		if err != nil || len(songs) < 20 {
			results = append(results, checkResult{
				Name: "搜索", Pass: false,
				Detail:  fmt.Sprintf("解析到 %d 首（期望 ≥20）", len(songs)),
				Failure: "structure",
			})
			return
		}
		if songs[0].ID == "" || songs[0].Title == "" || songs[0].Extra == nil {
			results = append(results, checkResult{Name: "搜索", Pass: false, Detail: "字段不完整", Failure: "structure"})
			return
		}
		results = append(results, checkResult{Name: "搜索", Pass: true, Detail: fmt.Sprintf("%d 首，字段完整", len(songs))})
	}()

	// 用例 2：榜单至少 7 个平台分组。
	func() {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		html, err := h.explore.fetchHTML(ctx, "/music/toplists", nil)
		if err != nil {
			results = append(results, checkResult{Name: "榜单", Pass: false, Detail: "请求失败", Failure: "request"})
			return
		}
		groups, err := parse.Toplists(html, nil)
		if err != nil || len(groups) < 7 {
			results = append(results, checkResult{
				Name: "榜单", Pass: false,
				Detail:  fmt.Sprintf("解析到 %d 个平台分组（期望 ≥7）", len(groups)),
				Failure: "structure",
			})
			return
		}
		results = append(results, checkResult{Name: "榜单", Pass: true, Detail: fmt.Sprintf("%d 个平台分组", len(groups))})
	}()

	// 用例 3：本地库 total > 0。
	func() {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		var out struct {
			Total int `json:"total"`
		}
		if err := h.client.GetJSON(ctx, "/music/local_music", url.Values{"limit": []string{"1"}}, &out); err != nil {
			results = append(results, checkResult{Name: "本地库", Pass: false, Detail: "请求失败", Failure: "request"})
			return
		}
		if out.Total <= 0 {
			results = append(results, checkResult{Name: "本地库", Pass: false, Detail: "库为空", Failure: "structure"})
			return
		}
		results = append(results, checkResult{Name: "本地库", Pass: true, Detail: fmt.Sprintf("%d 首", out.Total)})
	}()

	passed := 0
	for _, r := range results {
		if r.Pass {
			passed++
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"status":  map[bool]string{true: "ok", false: "degraded"}[passed == len(results)],
		"passed":  passed,
		"total":   len(results),
		"results": results,
	})
}
