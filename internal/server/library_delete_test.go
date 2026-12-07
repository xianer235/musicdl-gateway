package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// deleteStore 是可变的假曲库：删除后要真的少一条，
// 才能验证「网关把缓存作废了」，而不是只验证它转发了请求。
type deleteStore struct {
	mu     sync.Mutex
	tracks []Track
}

func (s *deleteStore) list() []Track {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Track(nil), s.tracks...)
}

func (s *deleteStore) remove(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range s.tracks {
		if t.ID == id {
			s.tracks = append(s.tracks[:i], s.tracks[i+1:]...)
			return true
		}
	}
	return false
}

// fakeDeleteUpstream 模拟 music-dl 的本地库：GET 列表 + DELETE 单曲。
//
// 删除行为对齐上游实现（internal/web/local_music.go）：
// id 解析不到曲目时返回 400「本地音乐不存在或已不在下载目录内」，
// 成功时返回 {"status":"ok"}。
func fakeDeleteUpstream(t *testing.T, store *deleteStore) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/music/login":
			_ = r.ParseForm()
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/music"})
			http.Redirect(w, r, "/music", http.StatusFound)

		case r.URL.Path == "/music/local_music" && r.Method == http.MethodDelete:
			id := r.URL.Query().Get("id")
			if !store.remove(id) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"本地音乐不存在或已不在下载目录内"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok"}`))

		case r.URL.Path == "/music/local_music":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":    len(store.list()),
				"offset":   0,
				"limit":    1000,
				"has_more": false,
				"tracks":   store.list(),
			})

		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func doDelete(t *testing.T, h http.Handler, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestLibraryDeleteRemovesTrackAndInvalidatesCache(t *testing.T) {
	store := &deleteStore{tracks: sampleTracks(3)}
	h := newHandler(t, fakeDeleteUpstream(t, store), true)

	// 先读一次，让网关把整库灌进缓存。
	rec := do(t, h, "/api/library/tracks", testToken)
	var before tracksBody
	if err := json.Unmarshal(rec.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if before.Total != 3 {
		t.Fatalf("初始 total = %d，期望 3", before.Total)
	}

	rec = doDelete(t, h, "/api/library/tracks/id-001", testToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	var deleted struct {
		Deleted bool   `json:"deleted"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &deleted); err != nil {
		t.Fatal(err)
	}
	if !deleted.Deleted || deleted.ID != "id-001" {
		t.Errorf("删除响应不对：%+v", deleted)
	}

	// 关键：缓存必须作废，否则 App 刷新还能看到已删的歌。
	rec = do(t, h, "/api/library/tracks", testToken)
	var after tracksBody
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatal(err)
	}
	if after.Total != 2 {
		t.Fatalf("删除后 total = %d，期望 2（缓存未失效）", after.Total)
	}
	for _, tr := range after.Tracks {
		if tr.ID == "id-001" {
			t.Error("已删除的曲目仍出现在列表里")
		}
	}
}

func TestLibraryDeleteUnknownIDIs404(t *testing.T) {
	store := &deleteStore{tracks: sampleTracks(2)}
	h := newHandler(t, fakeDeleteUpstream(t, store), true)

	rec := doDelete(t, h, "/api/library/tracks/不存在的-id", testToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404，body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "not_found") {
		t.Errorf("错误码应为 not_found，body=%s", rec.Body.String())
	}
}

// 曲目在缓存里、但磁盘上已经被别人删掉：上游回 400。
// 网关要翻成 404（这首歌没了），不能报 502「连不上 NAS」。
func TestLibraryDeleteUpstreamBadRequestBecomesNotFound(t *testing.T) {
	store := &deleteStore{tracks: sampleTracks(2)}
	h := newHandler(t, fakeDeleteUpstream(t, store), true)

	// 先灌缓存，再手工把文件从假上游移除，模拟"列表里还有、文件已没了"。
	_ = do(t, h, "/api/library/tracks", testToken)
	store.remove("id-000")

	rec := doDelete(t, h, "/api/library/tracks/id-000", testToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404，body=%s", rec.Code, rec.Body.String())
	}
}

func TestLibraryDeleteRequiresToken(t *testing.T) {
	store := &deleteStore{tracks: sampleTracks(1)}
	h := newHandler(t, fakeDeleteUpstream(t, store), true)

	rec := doDelete(t, h, "/api/library/tracks/id-000", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d，期望 401", rec.Code)
	}
}
