package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// maxDownloadBatch 是 C2 单批上限，与 02 文档约定一致（上游允许 2000，
// 但网关按功能清单收紧到 100，避免手机端一次提交太大）。
const maxDownloadBatch = 100

// downloadsHandler 实现 C2/C3/C4/C5：存到 NAS 的入队与队列查询。
//
// 上游写接口要求登录态 + X-Requested-With，这些都由 upstream.Client 处理；
// 账号密码永远只在网关配置里，不下发 App。
type downloadsHandler struct {
	client jsonPostClient
}

// jsonPostClient 是 *upstream.Client 相关方法的子集。
type jsonPostClient interface {
	GetJSON(ctx context.Context, p string, q url.Values, v any) error
	PostJSON(ctx context.Context, p string, body []byte, v any) error
	DeleteJSON(ctx context.Context, p string, q url.Values, v any) error
}

// downloadSong 是 App 提交的单曲形状。
//
// 两个歌名字段都收：App 内部叫 title，02 文档的契约写的是 name。
// 收下之后统一由 [name] 取值，提交上游时再转成上游要的形状（见 [upstreamSong]）。
type downloadSong struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Title  string `json:"title"`
	Name   string `json:"name,omitempty"`
	Artist string `json:"artist"`
	Album  string `json:"album"`
	Cover  string `json:"cover"`
	Extra  string `json:"extra"` // 原样 JSON 字符串
	Embed  bool   `json:"embed,omitempty"`
}

func (s downloadSong) name() string {
	if s.Title != "" {
		return s.Title
	}
	return s.Name
}

// upstreamSong 是提交给上游 /music/api/downloads/queue 的单曲形状。
//
// 上游只认 name，没有 title。这里必须显式转换，不能把 downloadSong 原样
// 序列化发出去：曾经就是这样，App 传 title、上游读 name 读不到，下载队列里的
// 文件名全成了「Unknown - 歌手」，歌名丢失。
type upstreamSong struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Name   string `json:"name"`
	Artist string `json:"artist"`
	Album  string `json:"album"`
	Cover  string `json:"cover"`
	Extra  string `json:"extra"`
	Embed  bool   `json:"embed,omitempty"`
}

// C2: POST /api/downloads  {songs:[...]}
func (h *downloadsHandler) enqueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Songs []downloadSong `json:"songs"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	if len(body.Songs) == 0 {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("歌曲列表为空")))
		return
	}
	if len(body.Songs) > maxDownloadBatch {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("单批最多 %d 首", maxDownloadBatch)))
		return
	}

	// 去重与提交细节与 C7 自动入库共用，见 enqueueSongs。
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	added, skipped, requestID, err := h.enqueueSongs(ctx, body.Songs)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{
		"accepted":  added,
		"skipped":   skipped,
		"requestId": requestID,
	})
}

// enqueueSongs 是 C2（App 提交）与 C7（点播自动入库）共用的入队逻辑：
// 同批去重、把网关封面代理地址还原成上游原始地址、提交上游队列。
//
// 返回 requestID 便于 App 与上游日志对齐；上游成功时 added/existing 来自上游统计。
func (h *downloadsHandler) enqueueSongs(ctx context.Context, input []downloadSong) (added, skipped int, requestID string, err error) {
	seen := map[string]bool{}
	songs := make([]upstreamSong, 0, len(input))
	for _, s := range input {
		if s.ID == "" || s.Source == "" {
			continue
		}
		key := s.Source + ":" + s.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		songs = append(songs, upstreamSong{
			ID:     s.ID,
			Source: s.Source,
			// 探索接口给出的 cover 是网关自己的代理地址，App 会原样回传。
			// 上游不认识这个路径，必须换回原始图片地址再提交。
			Name:   s.name(),
			Artist: s.Artist,
			Album:  s.Album,
			Cover:  originalCoverURL(s.Cover),
			Extra:  s.Extra,
			Embed:  s.Embed,
		})
	}
	if len(songs) == 0 {
		return 0, 0, "", httpx.ErrInvalidRequest.Wrap(fmt.Errorf("没有有效歌曲"))
	}

	requestID, err = newRequestID()
	if err != nil {
		return 0, 0, "", httpx.ErrInternal.Wrap(err)
	}
	payload := map[string]any{
		"request_id": requestID,
		"songs":      songs,
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return 0, 0, "", httpx.ErrInternal.Wrap(err)
	}

	var out struct {
		Added    int `json:"added"`
		Existing int `json:"existing"`
	}
	if err := h.client.PostJSON(ctx, "/music/api/downloads/queue", buf, &out); err != nil {
		return 0, 0, requestID, err
	}
	return out.Added, out.Existing, requestID, nil
}

// C3: POST /api/downloads/container  {kind, source, id}
func (h *downloadsHandler) container(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind    string `json:"kind"`
		ID      string `json:"id"`
		Source  string `json:"source"`
		Link    string `json:"link"`
		Creator string `json:"creator"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	if body.ID == "" || body.Kind == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 kind 或 id")))
		return
	}
	requestID, err := newRequestID()
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInternal.Wrap(err))
		return
	}
	payload := map[string]any{
		"request_id": requestID,
		"kind":       body.Kind,
		"id":         body.ID,
		"source":     body.Source,
		"link":       body.Link,
		"creator":    body.Creator,
	}
	buf, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	var out struct {
		Added          int `json:"added"`
		Existing       int `json:"existing"`
		Total          int `json:"total"`
		SkippedLocal   int `json:"skipped_local"`
		SkippedInvalid int `json:"skipped_invalid"`
	}
	if err := h.client.PostJSON(ctx, "/music/api/downloads/queue/container", buf, &out); err != nil {
		// C3 降级策略：container 失败时返回明确错误，让 App 退回逐首 C2。
		httpx.WriteError(w, r, httpx.ErrUpstreamUnreachable.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{
		"accepted": out.Added,
		"skipped":  out.Existing + out.SkippedLocal + out.SkippedInvalid,
		"total":    out.Total,
	})
}

// C4: GET /api/downloads?status=&page=
func (h *downloadsHandler) list(w http.ResponseWriter, r *http.Request) {
	page := r.URL.Query().Get("page")
	if page == "" {
		page = "1"
	}
	q := url.Values{}
	q.Set("page", page)
	if status := r.URL.Query().Get("status"); status != "" {
		q.Set("status", status)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	// 上游队列任务字段较多且可能随版本变化，这里只取需要的字段，
	// 其余忽略，保证归一化后的形状稳定。
	var raw struct {
		Tasks []struct {
			ID      any    `json:"id"`
			Status  string `json:"status"`
			Name    string `json:"name"`
			Title   string `json:"title"`
			Artist  string `json:"artist"`
			Error   string `json:"error"`
			Reason  string `json:"reason"`
			Source  string `json:"source"`
			AddedAt any    `json:"added_at"`
		} `json:"tasks"`
		Total      int            `json:"total"`
		Counts     map[string]int `json:"counts"`
		Page       int            `json:"page"`
		TotalPages int            `json:"total_pages"`
	}
	if err := h.client.GetJSON(ctx, "/music/api/downloads/queue", q, &raw); err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	type task struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Artist string `json:"artist"`
		Status string `json:"status"`
		Error  string `json:"error,omitempty"`
	}
	tasks := make([]task, 0, len(raw.Tasks))
	for _, t := range raw.Tasks {
		title := t.Title
		if title == "" {
			title = t.Name
		}
		errText := t.Error
		if errText == "" {
			errText = t.Reason
		}
		tasks = append(tasks, task{
			ID:     toStringAny(t.ID),
			Title:  title,
			Artist: t.Artist,
			Status: t.Status,
			Error:  errText,
		})
	}
	counts := raw.Counts
	if counts == nil {
		counts = map[string]int{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"tasks":      tasks,
		"total":      raw.Total,
		"counts":     counts,
		"page":       firstPositive(raw.Page, 1),
		"totalPages": raw.TotalPages,
		"hasMore":    raw.TotalPages > raw.Page,
		// 上游只给状态不给百分比，明确告诉 App 不要伪造进度条。
		"progressMode": "status",
	})
}

// C6: GET /api/downloads/history?page=&page_size=
//
// 上游 /music/api/downloads/records 存在且是稳定的 JSON（分页查询 SQLite 记录），
// 网关只做字段归一化：上游字段名是 Go 结构体的默认导出名（ID/Name/CreatedAt），
// App 端不应该依赖这种形状，所以统一成 tasks[].{id,title,artist,status,finishedAt}。
func (h *downloadsHandler) history(w http.ResponseWriter, r *http.Request) {
	page := 1
	if v, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page"))); err == nil && v > 0 {
		page = v
	}
	size := 20
	if v, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page_size"))); err == nil {
		size = v
	}
	if size < 1 {
		size = 20
	}
	if size > 100 {
		size = 100
	}

	q := url.Values{}
	q.Set("page", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(size))
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	var raw struct {
		Records []struct {
			ID        any    `json:"id"`
			Name      string `json:"name"`
			Artist    string `json:"artist"`
			Status    string `json:"status"`
			CreatedAt string `json:"createdAt"`
		} `json:"records"`
		Total int `json:"total"`
		Page  int `json:"page"`
	}
	if err := h.client.GetJSON(ctx, "/music/api/downloads/records", q, &raw); err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	type task struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		Artist     string `json:"artist"`
		Status     string `json:"status"`
		FinishedAt string `json:"finishedAt"`
	}
	tasks := make([]task, 0, len(raw.Records))
	for _, rec := range raw.Records {
		// 上游用 time.Time 的默认序列化（带纳秒的 RFC3339），
		// 归一成秒级 RFC3339，App 的日期解析不用区分纳秒。
		finished := rec.CreatedAt
		if t, err := time.Parse(time.RFC3339Nano, rec.CreatedAt); err == nil {
			finished = t.UTC().Format(time.RFC3339)
		}
		tasks = append(tasks, task{
			ID:         toStringAny(rec.ID),
			Title:      rec.Name,
			Artist:     rec.Artist,
			Status:     rec.Status,
			FinishedAt: finished,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"tasks": tasks,
		"total": raw.Total,
		"page":  firstPositive(raw.Page, page),
	})
}

// C5: POST /api/downloads/{id}/retry|cancel, DELETE /api/downloads/{id}
func (h *downloadsHandler) action(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	action := r.PathValue("action")
	if id == "" || action == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 id 或 action")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var out map[string]any
	var err error
	switch action {
	case "cancel", "retry":
		err = h.client.PostJSON(ctx, "/music/api/downloads/queue/"+url.PathEscape(id)+"/"+action, nil, &out)
	case "delete":
		err = h.client.DeleteJSON(ctx, "/music/api/downloads/queue/"+url.PathEscape(id), nil, &out)
	default:
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("不支持的操作: %s", action)))
		return
	}
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func newRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "gw-" + hex.EncodeToString(b), nil
}

func toStringAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

// originalCoverURL 把网关自己的封面代理地址还原成上游原始图片地址。
//
// 探索/搜索接口返回的 cover 形如 `/api/cover?url=<escape 后的原图地址>`
// （线上也见过带域名的绝对形式）。App 把 cover 原样回传给存歌接口，
// 上游拿到这个路径既拉不到图也存不进标签，表现为"存进 NAS 的歌没有封面"。
//
// 只认 /api/cover 这一条路径：其他值（包括上游本来就该收到的裸地址）
// 一律原样返回，不做猜改。
func originalCoverURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path != "/api/cover" {
		return raw
	}
	original := strings.TrimSpace(u.Query().Get("url"))
	if original == "" {
		// 本地曲目封面走 `?id=`，没有外部地址可还原，交给上游自己处理。
		return raw
	}
	return original
}
