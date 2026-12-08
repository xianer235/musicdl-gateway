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
type lyricHandler struct {
	client htmlClient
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

	resp, err := h.client.Get(ctx, "/music/lyric", q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrUpstreamUnreachable.Wrap(err))
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httpx.WriteError(w, r, httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("歌词接口返回 %d", resp.StatusCode)))
		return
	}

	lrc := strings.TrimSpace(string(body))
	// 上游对无歌词的固定返回，归一成 null，让 App 显示"这首歌没有歌词"。
	if lrc == "" || strings.Contains(lrc, "纯音乐 / 无歌词") {
		slog.Info("歌词为空", "source", source, "id", id, "upstream_status", resp.StatusCode)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"lrc": nil})
		return
	}
	slog.Info("歌词已返回", "source", source, "id", id, "chars", len([]rune(lrc)))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"lrc":    lrc,
		"format": resp.Header.Get("X-Lyric-Format"),
	})
}
