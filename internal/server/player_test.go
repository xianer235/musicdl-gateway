package server

import (
	"net/http"
	"strings"
	"testing"
)

// /player 是给用户手动验收用的页面，必须满足两条：
//   - 不鉴权也能拿到（否则用户没法在浏览器里先填令牌）
//   - 返回的是 HTML，且引用了正确的接口路径
func TestPlayerPage(t *testing.T) {
	up := fakeUpstream(t)
	h := newHandler(t, up, true)

	rec := do(t, h, "/player", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q，期望 text/html", ct)
	}

	body := rec.Body.String()
	for _, want := range []string{"/healthz", "/api/library/tracks", "/api/play/local/"} {
		if !strings.Contains(body, want) {
			t.Errorf("页面里没引用 %q，用户点了会失败", want)
		}
	}
}

// 兜底的 404 不能把 /player 吃掉，也不能因为带了子路径就返回 HTML。
func TestPlayerPageOnlyExactPath(t *testing.T) {
	up := fakeUpstream(t)
	h := newHandler(t, up, true)

	rec := do(t, h, "/player/extra", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("/player/extra 状态码 = %d，期望 404", rec.Code)
	}
}
