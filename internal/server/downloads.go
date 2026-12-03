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
type downloadSong struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Title  string `json:"title"`
	Name   string `json:"name,omitempty"` // 兼容 App 传 name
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

	// 去重：同 source+id 只提交一次，避免重复入队。
	seen := map[string]bool{}
	songs := make([]downloadSong, 0, len(body.Songs))
	for _, s := range body.Songs {
		if s.ID == "" || s.Source == "" {
			continue
		}
		key := s.Source + ":" + s.ID
		if seen[key] {
			continue
		}
		seen[key] = true
		// 探索接口给出的 cover 是网关自己的代理地址，App 会原样回传。
		// 上游不认识这个路径，必须换回原始图片地址再提交。
		s.Cover = originalCoverURL(s.Cover)
		songs = append(songs, s)
	}
	if len(songs) == 0 {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("没有有效歌曲")))
		return
	}

	requestID, err := newRequestID()
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInternal.Wrap(err))
		return
	}
	payload := map[string]any{
		"request_id": requestID,
		"songs":      songs,
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInternal.Wrap(err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var out struct {
		Added    int `json:"added"`
		Existing int `json:"existing"`
	}
	if err := h.client.PostJSON(ctx, "/music/api/downloads/queue", buf, &out); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{
		"accepted": out.Added,
		"skipped":  out.Existing,
		"requestId": requestID,
	})
}

// C3: POST /api/downloads/container  {kind, source, id}
func (h *downloadsHandler) container(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Kind     string `json:"kind"`
		ID       string `json:"id"`
		Source   string `json:"source"`
		Link     string `json:"link"`
		Creator  string `json:"creator"`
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
