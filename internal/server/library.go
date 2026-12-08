package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/sign"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

const (
	// libraryPageSize 是向上游要一页的条数。实测上游上限 1000，超过会被截到 1000
	// 且 has_more 仍为 true —— 所以必须按返回条数推进 offset，不能按请求的 limit。
	libraryPageSize = 1000
	// libraryMaxTracks 是防御性上限：上游若返回 has_more 恒为 true，不至于无限翻页。
	libraryMaxTracks = 20000
	// libraryTTL 是整库缓存时长。1128 首拉一次约 2 次请求，
	// 5 分钟内复用不会明显变旧，而 NAS 上新增歌曲几分钟内就该出现。
	libraryTTL = 5 * time.Minute
	// streamTTL 是播放地址有效期。够听完一首长歌，又短到泄露后很快失效。
	streamTTL = 10 * time.Minute
)

// Track 是上游 /music/local_music 的单条记录。
//
// 只声明用得到的字段：上游返回 15 个字段，网关原样保留 extra（播放依赖它），
// 其余不需要的（size_text 之类）不解码，省内存也省得跟着上游改。
type Track struct {
	ID         string          `json:"id"`
	Source     string          `json:"source"`
	Name       string          `json:"name"`
	Artist     string          `json:"artist"`
	Album      string          `json:"album"`
	Cover      string          `json:"cover"`
	Duration   int             `json:"duration"`
	Filename   string          `json:"filename"`
	RelPath    string          `json:"rel_path"`
	Ext        string          `json:"ext"`
	Size       int64           `json:"size"`
	ModifiedAt string          `json:"modified_at"`
	Missing    json.RawMessage `json:"missing"`
	Extra      map[string]any  `json:"extra"`
}

// Library 缓存整个本地音乐库。
//
// 为什么不每次请求都向上游翻页：1128 首要 2 次上游请求，且播放时只知道 id、
// 需要 name/artist/extra 才能拼出上游的流地址。整库放内存（约 700KB）
// 让 /api/play 只凭一个 id 就能工作，App 侧不用回传一堆字段。
type Library struct {
	client *upstream.Client
	ttl    time.Duration

	mu       sync.RWMutex
	tracks   []Track
	byID     map[string]int
	loadedAt time.Time
}

// NewLibrary 构造空缓存，首次请求时才去上游拉。
func NewLibrary(c *upstream.Client) *Library {
	return &Library{client: c, ttl: libraryTTL}
}

// All 返回整库快照。
//
// 上游失败时，如果手里有旧数据就返回旧的（列表短暂缺新歌，比 App 直接打不开好），
// 只有第一次加载失败才把错误抛上去。
func (l *Library) All(ctx context.Context) ([]Track, error) {
	l.mu.RLock()
	fresh := !l.loadedAt.IsZero() && time.Since(l.loadedAt) < l.ttl
	cached := l.tracks
	l.mu.RUnlock()
	if fresh && cached != nil {
		return cached, nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	// 双检：等锁期间可能已有别的请求加载完成。
	if !l.loadedAt.IsZero() && time.Since(l.loadedAt) < l.ttl && l.tracks != nil {
		return l.tracks, nil
	}

	if err := l.reloadLocked(ctx); err != nil {
		if len(l.tracks) > 0 {
			slog.Warn("刷新本地库失败，继续用缓存", "err", err)
			return l.tracks, nil
		}
		return nil, err
	}
	return l.tracks, nil
}

// Invalidate 让下一次 All 重新向上游拉取。
//
// 删歌之后必须调用：否则 5 分钟缓存里还留着已经不存在的曲目，
// App 刷新列表仍然能看见它、点播放才发现文件没了。
// 只清 loadedAt 不清 tracks：重拉失败时还能退回旧数据，列表不会突然空掉。
func (l *Library) Invalidate() {
	l.mu.Lock()
	l.loadedAt = time.Time{}
	l.mu.Unlock()
}

// ByID 按 id 取单曲。调用前不要求先调 All。
func (l *Library) ByID(ctx context.Context, id string) (Track, bool, error) {
	if _, err := l.All(ctx); err != nil {
		return Track{}, false, err
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	i, ok := l.byID[id]
	if !ok || i < 0 || i >= len(l.tracks) {
		return Track{}, false, nil
	}
	return l.tracks[i], true, nil
}

// reloadLocked 全量翻页拉取。调用方必须已持有写锁。
func (l *Library) reloadLocked(ctx context.Context) error {
	all := make([]Track, 0, 1200)
	for offset := 0; offset < libraryMaxTracks; {
		q := url.Values{}
		q.Set("offset", strconv.Itoa(offset))
		q.Set("limit", strconv.Itoa(libraryPageSize))

		var page struct {
			Total   int     `json:"total"`
			Tracks  []Track `json:"tracks"`
			HasMore bool    `json:"has_more"`
		}
		if err := l.client.GetJSON(ctx, "/music/local_music", q, &page); err != nil {
			return err
		}
		if len(page.Tracks) == 0 {
			break
		}
		all = append(all, page.Tracks...)
		if !page.HasMore {
			break
		}
		offset += len(page.Tracks)
	}

	idx := make(map[string]int, len(all))
	for i := range all {
		idx[all[i].ID] = i
	}
	l.tracks = all
	l.byID = idx
	l.loadedAt = time.Now()
	slog.Info("本地库已刷新", "tracks", len(all))
	return nil
}

// ---- 对外 DTO ----

// trackDTO 是对 App 的统一歌曲形状（见 02 文档 A 节）。
// name → title 的改名就在这里做，App 侧不用记上游字段名。
type trackDTO struct {
	ID          string         `json:"id"`
	Source      string         `json:"source"`
	Title       string         `json:"title"`
	Artist      string         `json:"artist"`
	Album       string         `json:"album"`
	Duration    int            `json:"duration"`
	Cover       string         `json:"cover"`
	Extra       map[string]any `json:"extra,omitempty"`
	Bitrate     string         `json:"bitrate,omitempty"`
	PreviewOnly bool           `json:"previewOnly"`
	Filename    string         `json:"filename,omitempty"`
	Ext         string         `json:"ext,omitempty"`
	Size        int64          `json:"size,omitempty"`
}

func toDTO(t Track) trackDTO {
	return trackDTO{
		ID:          t.ID,
		Source:      "local",
		Title:       t.Name,
		Artist:      t.Artist,
		Album:       t.Album,
		Duration:    t.Duration,
		Cover:       localCoverPath(t.ID, t.Cover),
		Extra:       t.Extra,
		PreviewOnly: false,
		Filename:    t.Filename,
		Ext:         t.Ext,
		Size:        t.Size,
	}
}

// coverPath 把上游封面地址转成网关代理路径。
//
// 本地曲目的 cover 多为空串（实测 200 条里 103 条为空），此时给空串，
// App 用占位图，不要让 App 去请求一个必然 404 的地址。
func coverPath(raw string) string {
	if raw == "" {
		return ""
	}
	return "/api/cover?url=" + url.QueryEscape(raw)
}

// localCoverPath 是本地曲目专用的封面路径。
//
// **本地曲目一律按 id 取图**，不走上游给的 cover 字段，原因有两条：
//  1. 上游给的 cover 常是相对路径（`/local_music/cover?id=...`），
//     而 /api/cover?url= 只接受 http/https 绝对地址，转过去必然 400；
//  2. 即便上游给的是绝对地址，那也指向内网（music-dl 自己），
//     会被 /api/cover 的 SSRF 检查拦掉。
//
// 按 id 走的是固定上游路径 /music/local_music/cover，不做 URL 校验，
// 而且它覆盖两种情况：文件内嵌封面、同目录同名图片。
// 2026-12-08 之前这里的逻辑是「上游 cover 非空就用 url 代理」，
// 结果 App 侧 NAS 曲目一首封面都显示不出来（歌词正常，因为歌词不走 URL）。
func localCoverPath(id, rawCover string) string {
	if id != "" {
		return "/api/cover?id=" + url.QueryEscape(id)
	}
	// 没有 id 时才退回原始地址，纯属兜底（正常列表项都有 id）。
	return coverPath(rawCover)
}

// ---- handlers ----

type libraryHandler struct {
	lib       *Library
	signer    *sign.Signer
	streamTTL time.Duration
}

// ServeHTTP 让 libraryHandler 直接作为列表端点使用；
// 播放端点用 http.HandlerFunc(h.servePlay) 单独挂载（路径参数不同）。
func (h *libraryHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.serveTracks(w, r)
}

// serveTracks 实现 D1：GET /api/library/tracks
func (h *libraryHandler) serveTracks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	offset := atoi(q.Get("offset"), 0)
	if offset < 0 {
		offset = 0
	}
	limit := atoi(q.Get("limit"), 50)
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	tracks, err := h.lib.All(r.Context())
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	items := tracks
	if kw := strings.TrimSpace(q.Get("q")); kw != "" {
		items = filterTracks(items, kw)
	}
	if s := q.Get("sort"); s != "" {
		items = sortTracks(items, s)
	}

	total := len(items)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}

	out := make([]trackDTO, 0, end-offset)
	for _, t := range items[offset:end] {
		out = append(out, toDTO(t))
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"tracks":  out,
		"total":   total,
		"offset":  offset,
		"limit":   limit,
		"hasMore": end < total,
	})
}

// servePlay 实现 B1 的本地版本：GET /api/play/local/{id}
//
// 本地曲目必然可播（文件就在 NAS 上），所以跳过上游的 /inspect 预检
// —— 省掉一次往返，点播放即刻出地址。在线源的 inspect + 换源留给搜索阶段。
func (h *libraryHandler) servePlay(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		httpx.WriteError(w, r, httpx.ErrNotFound.Wrap(errMissingID))
		return
	}

	t, ok, err := h.lib.ByID(r.Context(), id)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	if !ok {
		httpx.WriteError(w, r, httpx.ErrNotFound.Wrap(errTrackNotFound))
		return
	}

	// extra 必须原样透传回上游：部分源的播放地址全靠它，丢了就取不到音源。
	extraJSON := ""
	if len(t.Extra) > 0 {
		if b, mErr := json.Marshal(t.Extra); mErr == nil {
			extraJSON = string(b)
		}
	}

	expires := time.Now().Add(h.streamTTL)
	token, err := h.signer.Sign(streamClaims{
		Source: "local",
		ID:     t.ID,
		Name:   t.Name,
		Artist: t.Artist,
		Album:  t.Album,
		Cover:  t.Cover,
		Extra:  extraJSON,
		Exp:    expires.Unix(),
	})
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInternal.Wrap(err))
		return
	}

	streamPath := "/api/stream/" + token
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		// url 给绝对地址，播放器可直接用；path 给相对路径，
		// 反代域名/协议推断错误时 App 还有兜底可用。
		"url":          absoluteURL(r, streamPath),
		"path":         streamPath,
		"expiresAt":    expires.UTC().Format(time.RFC3339),
		"duration":     t.Duration,
		"previewOnly":  false,
		"switchedFrom": "",
		"song": map[string]any{
			"id":     t.ID,
			"source": "local",
			"title":  t.Name,
			"artist": t.Artist,
			"album":  t.Album,
			"cover":  localCoverPath(t.ID, t.Cover),
		},
	})
}

// ---- 小工具 ----

func filterTracks(in []Track, kw string) []Track {
	kw = strings.ToLower(kw)
	out := make([]Track, 0, len(in))
	for _, t := range in {
		if strings.Contains(strings.ToLower(t.Name), kw) ||
			strings.Contains(strings.ToLower(t.Artist), kw) ||
			strings.Contains(strings.ToLower(t.Album), kw) {
			out = append(out, t)
		}
	}
	return out
}

// sortTracks 支持 name / artist / album / size / duration。
// 未知取值按上游默认顺序（最近修改倒序）原样返回，不报错。
func sortTracks(in []Track, field string) []Track {
	out := make([]Track, len(in))
	copy(out, in)
	switch strings.ToLower(field) {
	case "name", "title":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	case "artist":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Artist < out[j].Artist })
	case "album":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Album < out[j].Album })
	case "size":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Size > out[j].Size })
	case "duration":
		sort.SliceStable(out, func(i, j int) bool { return out[i].Duration > out[j].Duration })
	case "recent", "newest", "modified":
		// 首页「新入库」用：按文件修改时间倒序，空时间排最后。
		// 上游给的是可比较的时间字符串（RFC3339 或 "2006-01-02 15:04:05"），
		// 同一种格式下直接按字典序比即可。
		sort.SliceStable(out, func(i, j int) bool { return out[i].ModifiedAt > out[j].ModifiedAt })
	}
	return out
}

func atoi(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// absoluteURL 推断网关对外的绝对地址。
//
// 反代场景靠 X-Forwarded-Proto 判断 https：1Panel 的 openresty 到网关是明文 HTTP，
// 只看 r.TLS 会拼出 http:// 地址，iOS 的 ATS 会直接拒绝播放。
func absoluteURL(r *http.Request, p string) string {
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		if r.TLS != nil {
			proto = "https"
		} else {
			proto = "http"
		}
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	return proto + "://" + host + p
}
