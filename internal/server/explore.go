package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/parse"
)

// maxHTMLBody 是网关愿意读入内存的 HTML 上限。
// 实测搜索页约 250KB、歌单页 500KB，8MB 留足余量，同时防止上游异常打爆小内存机器。
const maxHTMLBody = 8 << 20

// exploreHandler 承载 A1/A2/A3/A7 四个探索接口。
// 它们都走上游的 HTML 页面，解析逻辑集中在 internal/parse。
type exploreHandler struct {
	client    htmlClient
	coverBase string // 封面代理路径前缀，暂时固定 /api/cover?url=
}

// htmlClient 只依赖上游 Get，便于单测注入假实现。
type htmlClient interface {
	Get(ctx context.Context, p string, q url.Values) (*http.Response, error)
}

// fetchHTML 请求上游页面并返回 HTML 文本。
func (h *exploreHandler) fetchHTML(ctx context.Context, p string, q url.Values) (string, error) {
	return fetchHTMLPage(ctx, h.client, p, q)
}

// fetchHTMLPage 是包级的页面抓取，供探索接口与在线匹配（match.go）共用。
//
// 抽出来是为了让「状态码、体积上限、登录页特征」这三道检查只有一份实现：
// 在线匹配若漏掉登录页检查，会把登录页当搜索结果解析成空，静默匹配失败。
func fetchHTMLPage(ctx context.Context, client htmlClient, p string, q url.Values) (string, error) {
	resp, err := client.Get(ctx, p, q)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTMLBody+1))
	if err != nil {
		return "", httpx.ErrUpstreamUnreachable.Wrap(err)
	}
	if len(body) > maxHTMLBody {
		return "", httpx.ErrUpstreamParseFailed.Wrap(fmt.Errorf("上游页面超过 %d 字节", maxHTMLBody))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("上游页面返回 %d", resp.StatusCode))
	}
	html := string(body)
	// 登录页特征：上游未登录时会 302 到 /music/login（客户端已由 Do 处理重登），
	// 这里再兜一层，避免把登录页 HTML 交给解析器得到空数组。
	if strings.Contains(html, `<form id="login-form"`) || strings.Contains(html, `name="username"`) {
		return "", httpx.ErrUpstreamAuthFailed.Wrap(fmt.Errorf("上游返回登录页"))
	}
	return html, nil
}

// coverURL 把上游封面地址转成网关代理地址，与本地库 DTO 保持一致。
func (h *exploreHandler) coverURL(raw string) string {
	if raw == "" {
		return ""
	}
	return "/api/cover?url=" + url.QueryEscape(raw)
}

// parseSources 支持 sources=a&sources=b 与 sources=a,b 两种写法。
func parseSources(r *http.Request) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range r.URL.Query()["sources"] {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// A1 搜索：GET /api/search?q=&type=song|playlist|album&sources=
//
// 上游 /music/search 本身就会并发多个 sources 并做部分成功，
// 网关直接透传 sources，不重复实现并发，避免两层超时叠加。
func (h *exploreHandler) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 q")))
		return
	}
	typ := r.URL.Query().Get("type")
	if typ == "" {
		typ = "song"
	}
	if typ != "song" && typ != "playlist" && typ != "album" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("type 只能是 song/playlist/album")))
		return
	}

	// 歌单/专辑走的上游页面更重，给它更宽的超时兜底；单曲搜索保持 8 秒。
	// 早期「全平台歌单要 46 秒」是估算、实测正常几秒；这里的宽超时只是兜底，不代表预期耗时。
	timeout := 8 * time.Second
	if typ != "song" {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	values := url.Values{}
	values.Set("q", q)
	values.Set("type", typ)
	for _, s := range parseSources(r) {
		values.Add("sources", s)
	}
	if page := r.URL.Query().Get("page"); page != "" {
		values.Set("page", page)
	}
	if size := r.URL.Query().Get("page_size"); size != "" {
		values.Set("page_size", size)
	}

	html, err := h.fetchHTML(ctx, "/music/search", values)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	meta := parse.PageInfo(html)
	resp := map[string]any{
		"query":    q,
		"type":     typ,
		"page":     meta.Page,
		"pageSize": meta.PageSize,
		"total":    meta.Total,
		"hasMore":  meta.TotalPages > meta.Page,
	}

	switch typ {
	case "song":
		songs, err := parse.SongsStrict(html, h.coverURL)
		if err != nil {
			httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
			return
		}
		resp["songs"] = songs
	default:
		items, err := parse.Collections(html, h.coverURL)
		if err != nil {
			httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
			return
		}
		resp["collections"] = items
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// A2 榜单列表：GET /api/toplists
func (h *exploreHandler) toplists(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	html, err := h.fetchHTML(ctx, "/music/toplists", nil)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	groups, err := parse.Toplists(html, h.coverURL)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"groups": groups})
}

// A3 榜单详情：GET /api/toplists/{source}/{id}?page=
func (h *exploreHandler) toplistSongs(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("source")
	id := r.PathValue("id")
	if source == "" || id == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 source 或 id")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("source", source)
	q.Set("toplist_id", id)
	if name := r.URL.Query().Get("name"); name != "" {
		q.Set("toplist_name", name)
	}
	if page := r.URL.Query().Get("page"); page != "" {
		q.Set("page", page)
	}
	if size := r.URL.Query().Get("page_size"); size != "" {
		q.Set("page_size", size)
	}
	html, err := h.fetchHTML(ctx, "/music/toplist_songs", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	h.writeSongPage(w, r, html)
}

// A7 歌单详情：GET /api/playlists/{source}/{id}?page=
func (h *exploreHandler) playlist(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("source")
	id := r.PathValue("id")
	if source == "" || id == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 source 或 id")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("source", source)
	q.Set("id", id)
	if name := r.URL.Query().Get("name"); name != "" {
		q.Set("name", name)
	}
	if page := r.URL.Query().Get("page"); page != "" {
		q.Set("page", page)
	}
	if size := r.URL.Query().Get("page_size"); size != "" {
		q.Set("page_size", size)
	}
	html, err := h.fetchHTML(ctx, "/music/playlist", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	h.writeSongPage(w, r, html)
}

// A5 我的歌单：GET /api/user-playlists
func (h *exploreHandler) userPlaylists(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	q := url.Values{}
	for _, s := range parseSources(r) {
		q.Add("sources", s)
	}
	html, err := h.fetchHTML(ctx, "/music/user_playlists", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	items, err := parse.Collections(html, h.coverURL)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"collections": items})
}

// A4 推荐：GET /api/recommend
func (h *exploreHandler) recommend(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	q := url.Values{}
	for _, s := range parseSources(r) {
		q.Add("sources", s)
	}
	html, err := h.fetchHTML(ctx, "/music/recommend", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	items, err := parse.Collections(html, h.coverURL)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"collections": items})
}

// A6 歌单分类：GET /api/playlist-categories
func (h *exploreHandler) playlistCategories(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	q := url.Values{}
	for _, s := range parseSources(r) {
		q.Add("sources", s)
	}
	html, err := h.fetchHTML(ctx, "/music/playlist_categories", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	// 分类页是 .category-chip 链接，不是 .playlist-card，必须单独解析。
	items, err := parse.PlaylistCategories(html)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"categories": items})
}

// A6 分类下歌单：GET /api/category-playlists?source=&categoryId=
func (h *exploreHandler) categoryPlaylists(w http.ResponseWriter, r *http.Request) {
	source := r.URL.Query().Get("source")
	categoryID := r.URL.Query().Get("categoryId")
	if categoryID == "" {
		categoryID = r.URL.Query().Get("category_id")
	}
	if source == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 source")))
		return
	}
	// categoryID 允许为空：music-dl 的「全部」分类 href 就不带 category_id，
	// 上游各源会自己兜底（网易云→"全部"、QQ→"10000000"、咪咕→"华语"）。
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("source", source)
	if categoryID != "" {
		q.Set("category_id", categoryID)
	}
	if name := r.URL.Query().Get("categoryName"); name != "" {
		q.Set("category_name", name)
	}
	if page := r.URL.Query().Get("page"); page != "" {
		q.Set("page", page)
	}
	html, err := h.fetchHTML(ctx, "/music/category_playlists", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	items, err := parse.Collections(html, h.coverURL)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"collections": items})
}

// A8 专辑详情：GET /api/albums/{source}/{id}
func (h *exploreHandler) album(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("source")
	id := r.PathValue("id")
	if source == "" || id == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 source 或 id")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	q := url.Values{}
	q.Set("source", source)
	q.Set("id", id)
	if name := r.URL.Query().Get("name"); name != "" {
		q.Set("name", name)
	}
	if page := r.URL.Query().Get("page"); page != "" {
		q.Set("page", page)
	}
	html, err := h.fetchHTML(ctx, "/music/album", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	h.writeSongPage(w, r, html)
}

func (h *exploreHandler) writeSongPage(w http.ResponseWriter, r *http.Request, html string) {
	songs, err := parse.SongsStrict(html, h.coverURL)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(err))
		return
	}
	meta := parse.PageInfo(html)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"songs":      songs,
		"total":      meta.Total,
		"page":       firstPositive(meta.Page, 1),
		"pageSize":   firstPositive(meta.PageSize, len(songs)),
		"totalPages": meta.TotalPages,
		"hasMore":    meta.TotalPages > meta.Page,
	})
}

func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// parsePageSize 给单测用，确保上游 page_size 上限被钳制。
func parsePageSize(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	if n > 500 {
		return 500 // 上游上限
	}
	return n
}
