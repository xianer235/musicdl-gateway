package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/sign"
)

// seqGetter 按路径返回一串响应，用完后重复最后一个。
//
// 探测一首歌会多次问同一路径（先验原源、换源后再验），
// 固定返回值的 fake 表达不了「第一次失败第二次成功」。
type seqGetter struct {
	mu    sync.Mutex
	calls []string
	seq   map[string][]map[string]any
}

func (s *seqGetter) GetJSON(_ context.Context, p string, _ url.Values, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, p)
	list := s.seq[p]
	if len(list) == 0 {
		return nil
	}
	var data map[string]any
	if len(list) == 1 {
		data = list[0]
	} else {
		data = list[0]
		s.seq[p] = list[1:]
	}
	buf, _ := json.Marshal(data)
	return json.Unmarshal(buf, v)
}

func (s *seqGetter) count(p string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == p {
			n++
		}
	}
	return n
}

func newTestProbeHandler(g jsonGetter) *probeHandler {
	return &probeHandler{
		resolver: &resolver{
			client:    g,
			threshold: 0.75,
			switchTo:  []string{"qq", "kugou"},
		},
		cache: newProbeCache(time.Hour, time.Hour),
	}
}

func postProbe(t *testing.T, h *probeHandler, body string) probeResponse {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/tracks/probe", strings.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp probeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

type probeResponse struct {
	Results   map[string]probeResult `json:"results"`
	ElapsedMs int64                  `json:"elapsedMs"`
}

func TestProbePlayableIsCached(t *testing.T) {
	g := &seqGetter{seq: map[string][]map[string]any{
		"/music/inspect": {{"valid": true, "bitrate": "320 kbps"}},
	}}
	h := newTestProbeHandler(g)
	body := `{"songs":[{"source":"netease","id":"a1","name":"晴天","artist":"周杰伦"}]}`

	resp := postProbe(t, h, body)
	got := resp.Results["netease:a1"]
	if got.State != probeOK || got.Bitrate != "320 kbps" {
		t.Fatalf("结论 = %+v, 期望 ok/320 kbps", got)
	}
	if got.Cached {
		t.Error("第一次探测不该标 cached")
	}
	if got.Playable == nil || got.Playable.Source != "netease" || got.Playable.ID != "a1" {
		t.Errorf("playable = %+v", got.Playable)
	}

	// 第二次同一批：应命中缓存，不再打上游。
	resp = postProbe(t, h, body)
	got = resp.Results["netease:a1"]
	if !got.Cached {
		t.Error("第二次应命中缓存")
	}
	if n := g.count("/music/inspect"); n != 1 {
		t.Errorf("上游 inspect 调用 %d 次, 期望 1 次", n)
	}
}

func TestProbeDeadWhenSwitchFindsNothing(t *testing.T) {
	g := &seqGetter{seq: map[string][]map[string]any{
		// 明确失败且不可重试；换源接口没有数据 → 零分被过滤。
		"/music/inspect": {{"valid": false, "retryable": false, "reason": "not_found"}},
	}}
	h := newTestProbeHandler(g)

	resp := postProbe(t, h, `{"songs":[{"source":"netease","id":"dead","name":"x","artist":"y"}]}`)
	got := resp.Results["netease:dead"]
	if got.State != probeDead {
		t.Fatalf("结论 = %+v, 期望 dead", got)
	}
	if got.Reason != "not_found" {
		t.Errorf("reason = %q, 期望 not_found", got.Reason)
	}
	if got.Playable != nil {
		t.Errorf("dead 不该带 playable: %+v", got.Playable)
	}
}

func TestProbeSwitchToAnotherPlatform(t *testing.T) {
	g := &seqGetter{seq: map[string][]map[string]any{
		"/music/inspect": {
			{"valid": false, "retryable": false, "reason": "not_found"},
			{"valid": true, "bitrate": "128 kbps"},
		},
		"/music/switch_source": {
			{"id": "q1", "source": "qq", "name": "晴天", "artist": "周杰伦", "score": 0.92},
		},
	}}
	h := newTestProbeHandler(g)

	resp := postProbe(t, h, `{"songs":[{"source":"netease","id":"a1","name":"晴天","artist":"周杰伦"}]}`)
	got := resp.Results["netease:a1"]
	if got.State != probeOK {
		t.Fatalf("结论 = %+v, 期望 ok", got)
	}
	if got.SwitchedFrom != "netease" {
		t.Errorf("switchedFrom = %q, 期望 netease", got.SwitchedFrom)
	}
	if got.Playable == nil || got.Playable.Source != "qq" || got.Playable.ID != "q1" {
		t.Errorf("playable = %+v, 期望 qq:q1", got.Playable)
	}
}

// 限流、弱网属于临时问题，标成 dead 会让用户当天再也点不进去。
func TestProbeRetryableIsUnknown(t *testing.T) {
	g := &seqGetter{seq: map[string][]map[string]any{
		"/music/inspect": {{"valid": false, "retryable": true, "reason": "rate_limited"}},
	}}
	h := newTestProbeHandler(g)
	body := `{"songs":[{"source":"netease","id":"slow","name":"x","artist":"y"}]}`

	got := postProbe(t, h, body).Results["netease:slow"]
	if got.State != probeUnknown {
		t.Fatalf("结论 = %+v, 期望 unknown", got)
	}
	if n := g.count("/music/switch_source"); n != 0 {
		t.Errorf("可重试的失败不该去换源，实际调用 %d 次", n)
	}

	// unknown 不进缓存。
	postProbe(t, h, body)
	if n := g.count("/music/inspect"); n != 2 {
		t.Errorf("inspect 调用 %d 次, unknown 不该缓存", n)
	}
}

func TestProbeRejectsBadBatch(t *testing.T) {
	h := newTestProbeHandler(&seqGetter{})
	for _, body := range []string{`{"songs":[]}`, `{"songs":[{"source":"","id":""}]}`, `not json`} {
		r := httptest.NewRequest("POST", "/api/tracks/probe", strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Errorf("body=%q status=%d, 期望 400", body, w.Code)
		}
	}
}

// 列表探过之后，点击播放不该再等一次上游预检。
func TestPlayUsesProbeCache(t *testing.T) {
	g := &seqGetter{}
	h := &playHandler{
		resolver:  &resolver{client: g, threshold: 0.75, switchTo: []string{"qq"}},
		signer:    sign.NewSigner("test-token-at-least-16-chars"),
		streamTTL: 10 * time.Minute,
		probes:    newProbeCache(time.Hour, time.Hour),
	}
	h.probes.put("netease", "a1", probeEntry{
		State:    probeOK,
		Bitrate:  "320 kbps",
		Inspect:  inspectResult{Valid: true, Bitrate: "320 kbps"},
		Playable: &playParams{Source: "netease", ID: "a1", Name: "晴天", Artist: "周杰伦"},
	})

	r := httptest.NewRequest("GET", "/api/play/netease/a1?name=%E6%99%B4%E5%A4%A9", nil)
	r.SetPathValue("source", "netease")
	r.SetPathValue("id", "a1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if len(g.calls) != 0 {
		t.Errorf("命中探测缓存时不该调上游: %v", g.calls)
	}
}

func TestPlayRejectsProbedDead(t *testing.T) {
	g := &seqGetter{}
	h := &playHandler{
		resolver:  &resolver{client: g, threshold: 0.75, switchTo: []string{"qq"}},
		signer:    sign.NewSigner("test-token-at-least-16-chars"),
		streamTTL: 10 * time.Minute,
		probes:    newProbeCache(time.Hour, time.Hour),
	}
	h.probes.put("netease", "dead", probeEntry{State: probeDead, Reason: "not_found"})

	r := httptest.NewRequest("GET", "/api/play/netease/dead", nil)
	r.SetPathValue("source", "netease")
	r.SetPathValue("id", "dead")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != 422 {
		t.Fatalf("status=%d body=%s, 期望 422", w.Code, w.Body.String())
	}
	if len(g.calls) != 0 {
		t.Errorf("已知无源时不该再打上游: %v", g.calls)
	}
}
