package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/sign"
)

// fakeJSONGetter 按路径返回不同 JSON，记录调用过的路径。
type fakeJSONGetter struct {
	responses map[string]any
	calls     []string
}

func (f *fakeJSONGetter) GetJSON(_ context.Context, p string, _ url.Values, v any) error {
	f.calls = append(f.calls, p)
	data, ok := f.responses[p]
	if !ok {
		return nil
	}
	buf, _ := json.Marshal(data)
	return json.Unmarshal(buf, v)
}

func newTestPlayHandler(f jsonGetter) *playHandler {
	return &playHandler{
		resolver: &resolver{
			client:    f,
			threshold: 0.75,
			switchTo:  []string{"qq", "kugou"},
		},
		signer:    sign.NewSigner("test-token-at-least-16-chars"),
		streamTTL: 10 * time.Minute,
	}
}

func TestPlayValidNoSwitch(t *testing.T) {
	f := &fakeJSONGetter{responses: map[string]any{
		"/music/inspect": map[string]any{
			"valid": true, "status": "valid", "bitrate": "320 kbps",
		},
	}}
	h := newTestPlayHandler(f)
	r := httptest.NewRequest("GET", "/api/play/netease/abc?name=%E7%A8%BB%E9%A6%99&artist=%E5%91%A8%E6%9D%B0%E4%BC%A6&extra=%7B%22k%22%3A%22v%22%7D", nil)
	r.SetPathValue("source", "netease")
	r.SetPathValue("id", "abc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		URL          string `json:"url"`
		Path         string `json:"path"`
		Bitrate      string `json:"bitrate"`
		SwitchedFrom string `json:"switchedFrom"`
		Song         struct {
			Source string `json:"source"`
			ID     string `json:"id"`
		} `json:"song"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.Path, "/api/stream/") || !strings.Contains(resp.URL, resp.Path) {
		t.Errorf("流地址不对: url=%q path=%q", resp.URL, resp.Path)
	}
	if resp.Bitrate != "320 kbps" || resp.SwitchedFrom != "" || resp.Song.Source != "netease" {
		t.Errorf("响应字段错误: %+v", resp)
	}
	if len(f.calls) != 1 || f.calls[0] != "/music/inspect" {
		t.Errorf("不该调用换源: %v", f.calls)
	}
}

func TestPlaySwitchLowScoreRejected(t *testing.T) {
	f := &fakeJSONGetter{responses: map[string]any{
		"/music/inspect":       map[string]any{"valid": false, "reason": "not_found"},
		"/music/switch_source": map[string]any{"id": "demo", "source": "qq", "score": 0.53},
	}}
	h := newTestPlayHandler(f)
	r := httptest.NewRequest("GET", "/api/play/netease/abc?name=x", nil)
	r.SetPathValue("source", "netease")
	r.SetPathValue("id", "abc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("低分换源应返回 422, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestPlaySwitchHighScoreAccepted(t *testing.T) {
	f := &fakeJSONGetter{responses: map[string]any{
		"/music/inspect": map[string]any{"valid": false, "reason": "not_found"},
		"/music/switch_source": map[string]any{
			"id": "real-123", "source": "qq", "name": "稻香",
			"artist": "周杰伦", "score": 0.91,
			"extra": map[string]any{"hash": "abc"},
		},
	}}
	// 换源后第二次 inspect 必须返回可播——假 getter 按调用次数切换响应。
	callCount := 0
	seq := &sequenceGetter{inner: f, inspectResults: []any{
		map[string]any{"valid": false, "reason": "not_found"},
		map[string]any{"valid": true, "bitrate": "320 kbps"},
	}}
	_ = callCount
	h := newTestPlayHandler(seq)
	r := httptest.NewRequest("GET", "/api/play/netease/abc?name=%E7%A8%BB%E9%A6%99", nil)
	r.SetPathValue("source", "netease")
	r.SetPathValue("id", "abc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		SwitchedFrom string `json:"switchedFrom"`
		Song         struct {
			Source string `json:"source"`
			ID     string `json:"id"`
		} `json:"song"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.SwitchedFrom != "netease" || resp.Song.Source != "qq" || resp.Song.ID != "real-123" {
		t.Errorf("换源结果错误: %+v", resp)
	}
}

// sequenceGetter 让 inspect 每次返回不同结果，用于验证换源后二次预检。
type sequenceGetter struct {
	inner          *fakeJSONGetter
	inspectResults []any
	idx            int
}

func (s *sequenceGetter) GetJSON(ctx context.Context, p string, q url.Values, v any) error {
	if p == "/music/inspect" && s.idx < len(s.inspectResults) {
		data, _ := json.Marshal(s.inspectResults[s.idx])
		s.idx++
		return json.Unmarshal(data, v)
	}
	return s.inner.GetJSON(ctx, p, q, v)
}
