package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/parse"
	"github.com/xianer235/musicdl-gateway/internal/sign"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

// matchSearchHTML 是一条最小的搜索结果页：结构对得上 parse.Songs 即可。
const matchSearchHTML = `<html><body><ul class="result-list">
<li class="song-card" data-id="wy-9" data-source="netease" data-name="夜曲"
    data-artist="周杰伦" data-cover="https://img.example.com/yequ.jpg"></li>
</ul></body></html>`

// newMatchClient 造一个指向假上游的客户端。假上游必须能应答登录流程，
// 否则 upstream.Client 的懒登录会挡在第一个业务请求前面。
func newMatchClient(t *testing.T, handler http.HandlerFunc) *upstream.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/music/login" {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/music"})
			http.Redirect(w, r, "/music", http.StatusFound)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return upstream.NewClient(&config.Config{
		Token:           testToken,
		BaseURL:         base,
		UpstreamTimeout: 3 * time.Second,
	})
}

func TestNormalizeMusicName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"夜曲 (Live)", "夜曲"},
		{"夜曲【伴奏】", "夜曲"},
		{"  Long  Drive  ", "longdrive"},
		{"A-B_C.D", "abcd"},
		{"七里香（2004 原版）", "七里香"},
	}
	for _, c := range cases {
		if got := normalizeMusicName(c.in); got != c.want {
			t.Errorf("normalizeMusicName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPickBestMatchSkipsWrongArtist(t *testing.T) {
	songs := []parse.Song{
		{ID: "1", Source: "kuwo", Title: "夜曲", Artist: "别人", Cover: "https://img.example.com/wrong.jpg"},
		{ID: "2", Source: "netease", Title: "夜曲", Artist: "周杰伦", Cover: "https://img.example.com/right.jpg"},
	}
	got := pickBestMatch(songs, "夜曲", "周杰伦")
	if got == nil {
		t.Fatal("应当命中歌手正确的那条")
	}
	if got.ID != "2" {
		t.Fatalf("命中了 ID=%s，期望 2（不能拿错歌手的封面）", got.ID)
	}
}

func TestPickBestMatchPrefersExactTitle(t *testing.T) {
	songs := []parse.Song{
		{ID: "1", Source: "netease", Title: "夜曲 (Live)", Artist: "周杰伦", Cover: "https://img.example.com/live.jpg"},
		{ID: "2", Source: "netease", Title: "夜曲", Artist: "周杰伦", Cover: "https://img.example.com/studio.jpg"},
	}
	got := pickBestMatch(songs, "夜曲", "周杰伦")
	if got == nil || got.ID != "2" {
		t.Fatalf("应优先取歌名完全相同的那条，实际 %+v", got)
	}
}

func TestPickBestMatchRequiresCover(t *testing.T) {
	songs := []parse.Song{
		{ID: "1", Source: "netease", Title: "夜曲", Artist: "周杰伦"},
	}
	if got := pickBestMatch(songs, "夜曲", "周杰伦"); got != nil {
		t.Fatalf("没有封面的结果不该被采用，实际 %+v", got)
	}
}

// 匹配结果要缓存：同一首歌第二次播时不能再搜一遍。
func TestMatcherCachesHit(t *testing.T) {
	var calls atomic.Int32
	client := newMatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/music/search" {
			t.Errorf("意外路径 %s", r.URL.Path)
			return
		}
		calls.Add(1)
		_, _ = w.Write([]byte(matchSearchHTML))
	})

	m := newMatcher(client, nil)
	first := m.find(context.Background(), "夜曲", "周杰伦")
	if first == nil || first.Cover != "https://img.example.com/yequ.jpg" {
		t.Fatalf("第一次匹配结果不对：%+v", first)
	}
	second := m.find(context.Background(), "夜曲", "周杰伦")
	if second == nil || second.ID != first.ID {
		t.Fatalf("第二次应从缓存返回同样的结果，实际 %+v", second)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("上游搜索请求 %d 次，期望 1 次（第二次应命中缓存）", got)
	}
}

// 没匹配到也要缓存（负缓存），否则列表每次滚动都在搜同一批没图的歌。
func TestMatcherCachesMiss(t *testing.T) {
	var calls atomic.Int32
	client := newMatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`<html><body><ul class="result-list"></ul></body></html>`))
	})

	m := newMatcher(client, nil)
	if got := m.find(context.Background(), "不存在的歌", "无名"); got != nil {
		t.Fatalf("不该匹配到任何结果，实际 %+v", got)
	}
	if got := m.find(context.Background(), "不存在的歌", "无名"); got != nil {
		t.Fatalf("第二次仍不该匹配到，实际 %+v", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("上游搜索请求 %d 次，期望 1 次（负缓存应生效）", got)
	}
}

// 本地曲目没有内嵌封面时，/api/cover?id= 要自动去在线库找一张再返回。
func TestLocalCoverFallsBackToOnlineMatch(t *testing.T) {
	var proxied atomic.Int32
	client := newMatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/music/local_music":
			_, _ = w.Write([]byte(`{"total":1,"has_more":false,"tracks":[
				{"id":"local-1","source":"local","name":"夜曲","artist":"周杰伦"}]}`))
		case "/music/local_music/cover":
			// 文件里既没有内嵌封面，也没有同名图片
			http.NotFound(w, r)
		case "/music/search":
			_, _ = w.Write([]byte(matchSearchHTML))
		case "/music/cover_proxy":
			proxied.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("matched-image"))
		default:
			t.Errorf("意外路径 %s", r.URL.Path)
		}
	})

	lib := NewLibrary(client)
	h := &coverHandler{
		client:  client,
		token:   testToken,
		signer:  sign.NewCoverSigner(testToken),
		library: lib,
		matcher: newMatcher(client, lib),
	}

	values := url.Values{}
	values.Set("id", "local-1")
	req := httptest.NewRequest(http.MethodGet, coverRequestPath(values), nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q", ct)
	}
	if body := rec.Body.String(); body != "matched-image" {
		t.Errorf("返回的不是匹配到的封面：%q", body)
	}
	if proxied.Load() == 0 {
		t.Error("没有请求上游 cover_proxy，说明没走在线匹配")
	}
}

// 内嵌封面存在时不该触发在线搜索（省一次上游请求）。
func TestLocalCoverPrefersEmbedded(t *testing.T) {
	var searched atomic.Int32
	client := newMatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/music/local_music/cover":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("embedded"))
		case "/music/search":
			searched.Add(1)
		default:
			t.Errorf("意外路径 %s", r.URL.Path)
		}
	})

	h := &coverHandler{
		client: client,
		token:  testToken,
		signer: sign.NewCoverSigner(testToken),
	}

	values := url.Values{}
	values.Set("id", "local-1")
	req := httptest.NewRequest(http.MethodGet, coverRequestPath(values), nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "embedded" {
		t.Fatalf("应直接返回内嵌封面，实际 %d / %q", rec.Code, rec.Body.String())
	}
	if searched.Load() != 0 {
		t.Fatal("内嵌封面取到了就不该再搜在线库")
	}
}

// 本地曲目没有歌词时，/api/lyric/local/{id} 要按歌名匹配一份在线歌词。
func TestLocalLyricFallsBackToOnlineMatch(t *testing.T) {
	const onlineLRC = "[00:01.00]一群嗜血的蚂蚁"
	client := newMatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/music/local_music":
			_, _ = w.Write([]byte(`{"total":1,"has_more":false,"tracks":[
				{"id":"local-1","source":"local","name":"夜曲","artist":"周杰伦"}]}`))
		case "/music/lyric":
			if r.URL.Query().Get("source") == "local" {
				_, _ = w.Write([]byte(""))
				return
			}
			_, _ = w.Write([]byte(onlineLRC))
		case "/music/search":
			_, _ = w.Write([]byte(matchSearchHTML))
		default:
			t.Errorf("意外路径 %s", r.URL.Path)
		}
	})

	lib := NewLibrary(client)
	h := &lyricHandler{
		client:  client,
		library: lib,
		matcher: newMatcher(client, lib),
	}

	req := httptest.NewRequest(http.MethodGet, "/api/lyric/local/local-1", nil)
	req.SetPathValue("source", "local")
	req.SetPathValue("id", "local-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "一群嗜血的蚂蚁") {
		t.Fatalf("没有返回匹配到的在线歌词：%s", rec.Body.String())
	}
}
