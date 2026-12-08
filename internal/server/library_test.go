package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// fakeAudio 是假音频内容：4096 字节，每个字节可预测，方便校验区间是否切对。
func fakeAudio() []byte {
	b := make([]byte, 4096)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// fakeLibraryUpstream 模拟 music-dl 的本地库与流接口。
//
// 行为对齐实测结果：
//   - /music/local_music 支持 offset/limit，返回 total/has_more/tracks
//   - /music/download 支持 Range，返回 206 + Content-Range
func fakeLibraryUpstream(t *testing.T, tracks []Track) *httptest.Server {
	t.Helper()
	audio := fakeAudio()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/music/login":
			_ = r.ParseForm()
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/music"})
			http.Redirect(w, r, "/music", http.StatusFound)

		case "/music/local_music":
			q := r.URL.Query()
			offset := atoi(q.Get("offset"), 0)
			limit := atoi(q.Get("limit"), 200)
			if offset > len(tracks) {
				offset = len(tracks)
			}
			end := offset + limit
			if end > len(tracks) {
				end = len(tracks)
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total":    len(tracks),
				"offset":   offset,
				"limit":    limit,
				"has_more": end < len(tracks),
				"tracks":   tracks[offset:end],
			})

		case "/music/download":
			// 校验网关确实把播放需要的参数带全了。
			q := r.URL.Query()
			if q.Get("id") == "" || q.Get("source") == "" || q.Get("stream") != "1" {
				http.Error(w, "missing params", http.StatusBadRequest)
				return
			}
			serveRange(w, r, audio)

		case "/music/cover_proxy":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("fake-jpeg"))

		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// serveRange 按 RFC7233 处理单区间请求。
func serveRange(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Accept-Ranges", "bytes")

	spec := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
	if spec == "" || !strings.Contains(spec, "-") {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}

	startStr, endStr, _ := strings.Cut(spec, "-")
	start, _ := strconv.Atoi(startStr)
	end := len(body) - 1
	if endStr != "" {
		if v, err := strconv.Atoi(endStr); err == nil {
			end = v
		}
	}
	if start < 0 || start >= len(body) || start > end {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if end >= len(body) {
		end = len(body) - 1
	}

	chunk := body[start : end+1]
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(body)))
	w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(chunk)
}

func sampleTracks(n int) []Track {
	out := make([]Track, n)
	for i := 0; i < n; i++ {
		out[i] = Track{
			ID:       fmt.Sprintf("id-%03d", i),
			Source:   "local",
			Name:     fmt.Sprintf("歌名%03d", i),
			Artist:   fmt.Sprintf("歌手%d", i%3),
			Album:    "专辑",
			Duration: 200 + i,
			Filename: fmt.Sprintf("歌名%03d.mp3", i),
			Ext:      "mp3",
			Size:     int64(1000 + i),
			Extra: map[string]any{
				"ext":         "mp3",
				"file_id":     fmt.Sprintf("id-%03d", i),
				"local_music": "true",
			},
		}
	}
	return out
}

// tracksBody 是 /api/library/tracks 的响应形状。
type tracksBody struct {
	Tracks  []trackDTO `json:"tracks"`
	Total   int        `json:"total"`
	Offset  int        `json:"offset"`
	Limit   int        `json:"limit"`
	HasMore bool       `json:"hasMore"`
}

// playBody 是 /api/play/local/{id} 的响应形状。
type playBody struct {
	URL         string `json:"url"`
	Path        string `json:"path"`
	Duration    int    `json:"duration"`
	ExpiresAt   string `json:"expiresAt"`
	PreviewOnly bool   `json:"previewOnly"`
	Song        struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		Artist string `json:"artist"`
	} `json:"song"`
}

func TestLibraryTracksPagination(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(120))
	h := newHandler(t, srv, true)

	rec := do(t, h, "/api/library/tracks?limit=10&offset=110", testToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	var body tracksBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Total != 120 {
		t.Errorf("total = %d，期望 120", body.Total)
	}
	if len(body.Tracks) != 10 {
		t.Fatalf("返回 %d 条，期望 10", len(body.Tracks))
	}
	if body.HasMore {
		t.Error("最后一页 hasMore 应为 false")
	}
	if body.Tracks[0].ID != "id-110" {
		t.Errorf("首条 id = %q，期望 id-110", body.Tracks[0].ID)
	}
	// 上游字段 name 要映射成 title
	if body.Tracks[0].Title != "歌名110" {
		t.Errorf("title = %q，期望 歌名110", body.Tracks[0].Title)
	}
	if body.Tracks[0].Source != "local" {
		t.Errorf("source = %q", body.Tracks[0].Source)
	}
}

func TestLibraryTracksSearchAndDefaults(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(120))
	h := newHandler(t, srv, true)

	// 不带任何参数：默认 limit=50
	rec := do(t, h, "/api/library/tracks", testToken)
	var body tracksBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Limit != 50 || len(body.Tracks) != 50 {
		t.Fatalf("默认 limit = %d，返回 %d 条，期望 50", body.Limit, len(body.Tracks))
	}
	if !body.HasMore {
		t.Error("还有 70 条未返回，hasMore 应为 true")
	}

	// q 过滤：上游不支持，网关自己筛
	rec = do(t, h, "/api/library/tracks?q=%E6%AD%8C%E5%90%8D001", testToken)
	var hit tracksBody
	if err := json.Unmarshal(rec.Body.Bytes(), &hit); err != nil {
		t.Fatal(err)
	}
	if hit.Total != 1 || len(hit.Tracks) != 1 || hit.Tracks[0].ID != "id-001" {
		t.Errorf("搜索「歌名001」应命中 1 条，实际 total=%d tracks=%d", hit.Total, len(hit.Tracks))
	}
}

func TestLibraryTracksRequiresToken(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(5))
	h := newHandler(t, srv, true)

	rec := do(t, h, "/api/library/tracks", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d，期望 401", rec.Code)
	}
}

func TestPlayReturnsStreamURL(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(5))
	h := newHandler(t, srv, true)

	rec := do(t, h, "/api/play/local/id-002", testToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	var body playBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Path == "" || !strings.HasPrefix(body.Path, "/api/stream/") {
		t.Errorf("path = %q", body.Path)
	}
	if !strings.HasPrefix(body.URL, "http://") || !strings.HasSuffix(body.URL, body.Path) {
		t.Errorf("url = %q 与 path 不匹配", body.URL)
	}
	if body.Duration != 202 {
		t.Errorf("duration = %d，期望 202", body.Duration)
	}
	if body.Song.Title != "歌名002" {
		t.Errorf("song.title = %q", body.Song.Title)
	}
	if body.ExpiresAt == "" {
		t.Error("expiresAt 不应为空")
	}
}

func TestPlayUnknownID(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(5))
	h := newHandler(t, srv, true)

	rec := do(t, h, "/api/play/local/not-exist", testToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404", rec.Code)
	}
}

// 端到端：拿 play 返回的 path 去取流，验证 Range 透传。
func TestStreamRangePassthrough(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(3))
	h := newHandler(t, srv, true)

	rec := do(t, h, "/api/play/local/id-000", testToken)
	var play playBody
	if err := json.Unmarshal(rec.Body.Bytes(), &play); err != nil {
		t.Fatal(err)
	}

	// 1) 完整请求
	full := do(t, h, play.Path, "")
	if full.Code != http.StatusOK {
		t.Fatalf("完整取流状态码 = %d，body=%s", full.Code, full.Body.String())
	}
	if got := full.Header().Get("Content-Type"); got != "audio/mpeg" {
		t.Errorf("Content-Type = %q", got)
	}
	if full.Body.Len() != len(fakeAudio()) {
		t.Errorf("完整取流长度 = %d，期望 %d", full.Body.Len(), len(fakeAudio()))
	}
	if got := full.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("Accept-Ranges = %q", got)
	}

	// 2) Range 请求：播放器拖进度条走这条路径
	req := httptest.NewRequest(http.MethodGet, play.Path, nil)
	req.Header.Set("Range", "bytes=1024-2047")
	part := httptest.NewRecorder()
	h.ServeHTTP(part, req)

	if part.Code != http.StatusPartialContent {
		t.Fatalf("Range 状态码 = %d，期望 206", part.Code)
	}
	if got := part.Header().Get("Content-Range"); got != "bytes 1024-2047/4096" {
		t.Errorf("Content-Range = %q", got)
	}
	if part.Body.Len() != 1024 {
		t.Errorf("区间长度 = %d，期望 1024", part.Body.Len())
	}
	// 内容要真的是那一段
	if part.Body.Bytes()[0] != fakeAudio()[1024] {
		t.Error("返回的字节不是请求区间的起点")
	}
}

func TestStreamRejectsTamperedToken(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(2))
	h := newHandler(t, srv, true)

	rec := do(t, h, "/api/play/local/id-000", testToken)
	var play playBody
	if err := json.Unmarshal(rec.Body.Bytes(), &play); err != nil {
		t.Fatal(err)
	}

	// 改掉路径最后几个字符：签名必然对不上
	token := strings.TrimPrefix(play.Path, "/api/stream/")
	tampered := token[:len(token)-4] + "AAAA"
	bad := do(t, h, "/api/stream/"+tampered, "")
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("篡改令牌应返回 401，实际 %d", bad.Code)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bad.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != httpx.CodeUnauthorized {
		t.Errorf("code = %q", body.Error.Code)
	}
}

func TestCoverRejectsPrivateHost(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(1))
	h := newHandler(t, srv, true)

	for _, u := range []string{
		"http://127.0.0.1/a.jpg",
		"http://192.168.1.10/a.jpg",
		"http://localhost/a.jpg",
		"file:///etc/passwd",
	} {
		rec := do(t, h, "/api/cover?url="+urlQueryEscape(u), testToken)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s 应被拒绝（400），实际 %d", u, rec.Code)
		}
	}
}

func TestCoverProxiesPublicURL(t *testing.T) {
	srv := fakeLibraryUpstream(t, sampleTracks(1))
	h := newHandler(t, srv, true)

	rec := do(t, h, "/api/cover?url="+urlQueryEscape("https://p1.music.126.net/a.jpg"), testToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=604800") {
		t.Errorf("Cache-Control = %q", cc)
	}
}

func urlQueryEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, ":", "%3A"), "/", "%2F")
}

// 2026-12-08 的 bug：本地曲目封面经由 /api/cover?url= 代理，必然失败。
// 上游给的是相对路径（/local_music/cover?id=...）或内网地址，
// 两种都过不了 coverHandler 的校验，App 侧一首封面都显示不出来。
// 所以本地曲目必须无条件按 id 取图。
func TestLocalCoverPathAlwaysUsesID(t *testing.T) {
	cases := []struct {
		name     string
		id       string
		rawCover string
		want     string
	}{
		{"相对路径", "local-1", "/local_music/cover?id=local-1", "/api/cover?id=local-1"},
		{"内网绝对地址", "local-2", "http://music-dl:8080/local_music/cover?id=local-2", "/api/cover?id=local-2"},
		{"外网地址也按 id 取", "local-3", "https://p1.music.126.net/a.jpg", "/api/cover?id=local-3"},
		{"上游没给 cover", "local-4", "", "/api/cover?id=local-4"},
		{"没有 id 才退回原始地址", "", "https://p1.music.126.net/a.jpg", "/api/cover?url=https%3A%2F%2Fp1.music.126.net%2Fa.jpg"},
	}
	for _, c := range cases {
		if got := localCoverPath(c.id, c.rawCover); got != c.want {
			t.Errorf("%s: localCoverPath(%q, %q) = %q, want %q",
				c.name, c.id, c.rawCover, got, c.want)
		}
	}
}

// 「新入库」按文件修改时间倒序：这是首页唯一依赖时间排序的入口，
// 空时间必须排最后，否则没有 mtime 的老曲目会占满前十。
func TestSortTracksRecent(t *testing.T) {
	in := []Track{
		{ID: "a", Name: "a", ModifiedAt: "2026-12-01 10:00:00"},
		{ID: "old", Name: "old"},
		{ID: "c", Name: "c", ModifiedAt: "2026-12-08 09:00:00"},
		{ID: "b", Name: "b", ModifiedAt: "2026-12-05 20:00:00"},
	}
	got := sortTracks(in, "recent")
	want := []string{"c", "b", "a", "old"}
	for i := range want {
		if got[i].ID != want[i] {
			t.Fatalf("recent 排序第 %d 位 = %q，想要 %q", i, got[i].ID, want[i])
		}
	}
	if in[0].ID != "a" {
		t.Fatal("sortTracks 不应改动入参顺序")
	}
}
