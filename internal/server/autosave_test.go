package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeQueue 记录自动入库提交的歌曲。
type fakeQueue struct {
	got  chan []downloadSong
	err  error
	last []downloadSong
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{got: make(chan []downloadSong, 4)}
}

func (f *fakeQueue) enqueueSongs(_ context.Context, songs []downloadSong) (int, int, string, error) {
	f.last = songs
	f.got <- songs
	if f.err != nil {
		return 0, 0, "", f.err
	}
	return len(songs), 0, "req-test", nil
}

func TestAutoSaverDedupesWithinTenMinutes(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	a := newAutoSaver(newFakeQueue())
	a.now = func() time.Time { return now }

	if !a.claim("netease:123") {
		t.Fatal("首次应允许入队")
	}
	now = now.Add(9 * time.Minute)
	if a.claim("netease:123") {
		t.Error("10 分钟内重复点播不应再次入队")
	}
	now = now.Add(2 * time.Minute)
	if !a.claim("netease:123") {
		t.Error("超过 10 分钟后应允许再次入队")
	}
	// 不同曲目互不影响。
	if !a.claim("qq:999") {
		t.Error("不同曲目不应被去重")
	}
}

func TestAutoSaverSaveRestoresCoverAndSongShape(t *testing.T) {
	q := newFakeQueue()
	a := newAutoSaver(q)
	raw := "https://p1.music.126.net/cover.jpg"
	a.save("req-1", playParams{
		Source: "netease",
		ID:     "123",
		Name:   "稻香",
		Artist: "周杰伦",
		Album:  "魔杰座",
		Cover:  "/api/cover?url=" + "https%3A%2F%2Fp1.music.126.net%2Fcover.jpg",
		Extra:  `{"k":"v"}`,
	})

	select {
	case songs := <-q.got:
		if len(songs) != 1 {
			t.Fatalf("提交数量 = %d", len(songs))
		}
		s := songs[0]
		if s.ID != "123" || s.Source != "netease" || s.Name != "稻香" || s.Artist != "周杰伦" {
			t.Errorf("歌曲字段不对: %+v", s)
		}
		if s.Cover != raw {
			t.Errorf("cover = %q，期望还原成 %q", s.Cover, raw)
		}
		if s.Extra != `{"k":"v"}` {
			t.Errorf("extra = %q", s.Extra)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待入队超时")
	}
}

func TestAutoSaverFailureDoesNotPanic(t *testing.T) {
	q := newFakeQueue()
	q.err = context.DeadlineExceeded
	a := newAutoSaver(q)
	// 只验证失败路径不 panic、不阻塞调用方。
	a.save("req-2", playParams{Source: "qq", ID: "1", Name: "x"})
}

func TestPlayTriggersAutoSave(t *testing.T) {
	q := newFakeQueue()
	f := &fakeJSONGetter{responses: map[string]any{
		"/music/inspect": map[string]any{"valid": true, "status": "valid"},
	}}
	h := newTestPlayHandler(f)
	h.autoSave = newAutoSaver(q)

	r := httptest.NewRequest(
		http.MethodGet,
		"/api/play/netease/abc?name=x&autoSave=1",
		nil,
	)
	r.SetPathValue("source", "netease")
	r.SetPathValue("id", "abc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("播放接口 = %d（body=%s）", w.Code, w.Body.String())
	}

	select {
	case songs := <-q.got:
		if len(songs) != 1 || songs[0].ID != "abc" {
			t.Fatalf("自动入库内容不对: %+v", songs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("播放成功后未触发自动入库")
	}
}

// 不带 autoSave 参数时不能入库：开关现在只在 App 设置里，服务端没有
// 「全局强制入库」。如果这里退化成「有 autoSaver 就入库」，用户的开关
// 等于失效，且会把整库塞满。
func TestPlaySkipsAutoSaveWithoutRequestFlag(t *testing.T) {
	q := newFakeQueue()
	f := &fakeJSONGetter{responses: map[string]any{
		"/music/inspect": map[string]any{"valid": true, "status": "valid"},
	}}
	h := newTestPlayHandler(f)
	h.autoSave = newAutoSaver(q)

	r := httptest.NewRequest(http.MethodGet, "/api/play/netease/abc?name=x", nil)
	r.SetPathValue("source", "netease")
	r.SetPathValue("id", "abc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("播放接口 = %d（body=%s）", w.Code, w.Body.String())
	}

	select {
	case songs := <-q.got:
		t.Fatalf("没带 autoSave 却入库了: %+v", songs)
	case <-time.After(200 * time.Millisecond):
	}
}
