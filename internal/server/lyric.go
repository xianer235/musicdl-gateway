package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// lyricHandler 实现 B3：GET /api/lyric/{source}/{id}
//
// 上游 /music/lyric 对本地曲目（source=local）会自动读内嵌标签或同名 .lrc，
// 对在线曲目会按 name/artist 查在线库。网关只做透传与归一化。
//
// 唯一的增强：本地曲目两边都没有歌词时，按「歌名 + 歌手」在线匹配一份。
// 只在这一首被播放时触发，不做整库预取。
type lyricHandler struct {
	client  htmlClient
	library *Library
	matcher *matcher
}

func (h *lyricHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("source")
	id := r.PathValue("id")
	if source == "" || id == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少 source 或 id")))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	q := url.Values{}
	q.Set("source", source)
	q.Set("id", id)
	q.Set("format", "lrc")
	for _, key := range []string{"name", "artist", "album", "extra", "duration"} {
		if v := r.URL.Query().Get(key); v != "" {
			q.Set(key, v)
		}
	}

	lrc, format, err := h.fetchLyric(ctx, q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	if lrc == "" {
		// 本地曲目：文件里没有内嵌歌词，也没有同目录同名 .lrc。
		// 这是最常见的情况（NAS 上的老文件多半不带词），按在线库补一份。
		if source == "local" && h.matcher != nil {
			if online, onlineFormat := h.matchLyric(ctx, id); online != "" {
				slog.Info("歌词在线匹配命中", "id", id, "chars", len([]rune(online)))
				httpx.WriteJSON(w, http.StatusOK, map[string]any{
					"lrc":     online,
					"format":  onlineFormat,
					"matched": true,
				})
				return
			}
		}
		// 没有歌词是正常结论，归一成 null，让 App 显示「这首歌没有歌词」。
		slog.Info("歌词为空", "source", source, "id", id)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"lrc": nil})
		return
	}

	slog.Info("歌词已返回", "source", source, "id", id, "chars", len([]rune(lrc)))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"lrc":    lrc,
		"format": format,
	})
}

// fetchLyric 请求上游歌词。lrc 为空串表示上游明确回了「没有歌词」
// （空内容或固定的「纯音乐 / 无歌词」占位），不是错误。
func (h *lyricHandler) fetchLyric(ctx context.Context, q url.Values) (string, string, error) {
	resp, err := h.client.Get(ctx, "/music/lyric", q)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", httpx.ErrUpstreamUnreachable.Wrap(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("歌词接口返回 %d", resp.StatusCode))
	}

	lrc := strings.TrimSpace(string(body))
	if lrc == "" || strings.Contains(lrc, "纯音乐 / 无歌词") {
		return "", "", nil
	}
	return lrc, resp.Header.Get("X-Lyric-Format"), nil
}

// matchLyric 按歌名 + 歌手在线匹配一首，取它的歌词。
// 返回空串表示匹配不到，调用方保持「没有歌词」的结论。
func (h *lyricHandler) matchLyric(ctx context.Context, localID string) (string, string) {
	if h.library == nil {
		return "", ""
	}
	track, ok, err := h.library.ByID(ctx, localID)
	if err != nil {
		slog.Warn("歌词在线匹配：反查曲目失败", "id", localID, "err", err)
		return "", ""
	}
	if !ok {
		return "", ""
	}

	found := h.matcher.find(ctx, track.Name, track.Artist)
	if found == nil || found.Source == "" || found.ID == "" {
		return "", ""
	}

	q := url.Values{}
	q.Set("source", found.Source)
	q.Set("id", found.ID)
	q.Set("format", "lrc")
	q.Set("name", track.Name)
	q.Set("artist", track.Artist)

	lrc, format, err := h.fetchLyric(ctx, q)
	if err != nil {
		slog.Warn("歌词在线匹配：取词失败",
			"id", localID, "matchedSource", found.Source, "err", err)
		return "", ""
	}
	return lrc, format
}
