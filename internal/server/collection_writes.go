package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// 音乐库歌单的写接口：给 App 把本地歌单里的在线曲目镜像到 music-dl。
//
// 为什么单独一组 handler：D2 原有的 /api/library/collections 是只读透传，
// 契约里明确写了「不做写操作」。镜像是后来追加的能力，单独放一个文件，
// 只读路径不受影响。上游真正的写接口早就有（手工歌单可建/改名/加歌/删歌，
// 导入的歌单不可编辑），这里只做鉴权、限长和形状转换。
//
// 上游的写校验头（X-Requested-With，且不能透传 Origin）由 upstream.Client 处理。
const (
	maxCollectionNameBytes = 120
	maxCollectionSongBatch = 200
)

type collectionWriteClient interface {
	PostJSON(ctx context.Context, p string, body []byte, v any) error
	PutJSON(ctx context.Context, p string, body []byte, v any) error
	DeleteJSON(ctx context.Context, p string, q url.Values, v any) error
	DeleteJSONBody(ctx context.Context, p string, body []byte, v any) error
}

type collectionWriteHandler struct {
	client collectionWriteClient
}

type collectionSongDTO struct {
	ID       string          `json:"id"`
	Source   string          `json:"source"`
	Name     string          `json:"name,omitempty"`
	Artist   string          `json:"artist,omitempty"`
	Cover    string          `json:"cover,omitempty"`
	Duration int             `json:"duration,omitempty"`
	Extra    json.RawMessage `json:"extra,omitempty"`
}

type collectionNameRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type collectionSongsRequest struct {
	Songs []collectionSongDTO `json:"songs"`
}

// createCollection: POST /api/library/collections
func (h *collectionWriteHandler) create(w http.ResponseWriter, r *http.Request) {
	var req collectionNameRequest
	if !decodeCollectionBody(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > maxCollectionNameBytes {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(
			fmt.Errorf("歌单名不能为空且不得超过 %d 字", maxCollectionNameBytes)))
		return
	}
	body, err := json.Marshal(map[string]string{
		"name": name, "description": strings.TrimSpace(req.Description),
	})
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var out struct {
		ID   any    `json:"id"`
		Name string `json:"name"`
	}
	if err := h.client.PostJSON(ctx, "/music/collections", body, &out); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"id": toStringAny(out.ID), "name": out.Name,
	})
}

// renameCollection: PUT /api/library/collections/{id}
func (h *collectionWriteHandler) rename(w http.ResponseWriter, r *http.Request) {
	id, ok := collectionIDFromPath(w, r)
	if !ok {
		return
	}
	var req collectionNameRequest
	if !decodeCollectionBody(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > maxCollectionNameBytes {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(
			fmt.Errorf("歌单名不能为空且不得超过 %d 字", maxCollectionNameBytes)))
		return
	}
	body, err := json.Marshal(map[string]string{
		"name": name, "description": strings.TrimSpace(req.Description),
	})
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var out map[string]any
	if err := h.client.PutJSON(ctx, "/music/collections/"+id, body, &out); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// addSongs: POST /api/library/collections/{id}/songs
func (h *collectionWriteHandler) addSongs(w http.ResponseWriter, r *http.Request) {
	id, ok := collectionIDFromPath(w, r)
	if !ok {
		return
	}
	var req collectionSongsRequest
	if !decodeCollectionBody(w, r, &req) {
		return
	}
	if len(req.Songs) == 0 || len(req.Songs) > maxCollectionSongBatch {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(
			fmt.Errorf("每批需带 1~%d 首歌", maxCollectionSongBatch)))
		return
	}
	for _, song := range req.Songs {
		if strings.TrimSpace(song.ID) == "" || strings.TrimSpace(song.Source) == "" {
			httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(
				fmt.Errorf("每首歌都要有 id 和 source")))
			return
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	// 上游的批量接口忽略已有的 (song_id, source)，重复提交不会建出副本。
	var out struct {
		Requested int `json:"requested"`
		Added     int `json:"added"`
		Duplicate int `json:"duplicate"`
		Failed    int `json:"failed"`
	}
	if err := h.client.PostJSON(ctx, "/music/collections/"+id+"/songs/batch", body, &out); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"requested": out.Requested, "added": out.Added,
		"duplicate": out.Duplicate, "failed": out.Failed,
	})
}

// removeSongs: DELETE /api/library/collections/{id}/songs
func (h *collectionWriteHandler) removeSongs(w http.ResponseWriter, r *http.Request) {
	id, ok := collectionIDFromPath(w, r)
	if !ok {
		return
	}
	var req collectionSongsRequest
	if !decodeCollectionBody(w, r, &req) {
		return
	}
	if len(req.Songs) == 0 || len(req.Songs) > maxCollectionSongBatch {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(
			fmt.Errorf("每批需带 1~%d 首歌", maxCollectionSongBatch)))
		return
	}
	body, err := json.Marshal(req)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var out map[string]any
	if err := h.client.DeleteJSONBody(ctx, "/music/collections/"+id+"/songs", body, &out); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// deleteCollection: DELETE /api/library/collections/{id}
func (h *collectionWriteHandler) delete(w http.ResponseWriter, r *http.Request) {
	id, ok := collectionIDFromPath(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var out map[string]any
	if err := h.client.DeleteJSON(ctx, "/music/collections/"+id, nil, &out); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func collectionIDFromPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("歌单 id 必须是数字")))
		return "", false
	}
	return id, true
}

func decodeCollectionBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Body == nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("缺少请求体")))
		return false
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return false
	}
	return true
}
