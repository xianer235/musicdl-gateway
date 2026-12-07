package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

// libraryDeleteHandler 删除 NAS 上的一首歌（本地库唯一的写操作）。
//
// 安全边界：
//   - 只接受曲库缓存里存在的 id。用户传来的字符串先进 ByID 查一遍，
//     查不到直接 404，不会把任意值拼到上游查询里；
//   - 网关不碰文件系统，也不接收路径。真正的「文件必须在下载目录内」
//     由 music-dl 的 deleteLocalMusicTrack 校验（它是全仓唯一会 os.Remove 的地方）。
//
// 删除前 App 必须二次确认：这是不可逆操作。
type libraryDeleteHandler struct {
	lib    *Library
	client *upstream.Client
}

func (h *libraryDeleteHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(errors.New("缺少曲目 id")))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	// 先确认曲目在库里：这一步同时把 id 规范化成上游认识的形式。
	track, ok, err := h.lib.ByID(ctx, id)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	if !ok {
		httpx.WriteError(w, r, httpx.ErrNotFound.Wrap(errors.New("曲库里没有这个 id")))
		return
	}

	q := url.Values{}
	q.Set("id", track.ID)

	var out struct {
		Status string `json:"status"`
	}
	if err := h.client.DeleteJSON(ctx, "/music/local_music", q, &out); err != nil {
		// 上游用 400 表示「本地音乐不存在或已不在下载目录内」——常见于
		// 另一台设备刚删过，或者文件被手工移走。结果对用户是一样的：
		// 这首歌不该再出现，所以翻译成 404「没找到」，而不是 502「连不上」。
		// 但仍如实报失败：万一是磁盘权限问题，不能假装删成功。
		var apiErr *httpx.Error
		if errors.As(err, &apiErr) && apiErr.Code == httpx.CodeInvalidRequest {
			httpx.WriteError(w, r, httpx.ErrNotFound.Wrap(err))
			return
		}
		httpx.WriteError(w, r, err)
		return
	}

	// 缓存里还留着这首歌的话，App 刷新后仍会看到它。
	h.lib.Invalidate()

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":  true,
		"id":       track.ID,
		"filename": track.Filename,
	})
}
