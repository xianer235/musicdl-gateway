package server

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// failureStore 是 B4 的短期失败黑名单。
//
// 目的：同一首取不到音源的歌，24 小时内不再反复等待上游预检（通常 1~4 秒）。
// 纯内存，网关重启即清空——这正好符合"短期"语义，不需要持久化。
type failureStore struct {
	mu     sync.RWMutex
	items  map[string]time.Time
	ttl    time.Duration
	maxTTL int
}

func newFailureStore(ttl time.Duration) *failureStore {
	return &failureStore{items: map[string]time.Time{}, ttl: ttl}
}

func failureKey(source, id string) string { return source + ":" + id }

func (s *failureStore) blocked(source, id string) bool {
	s.mu.RLock()
	exp, ok := s.items[failureKey(source, id)]
	s.mu.RUnlock()
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		s.mu.Lock()
		delete(s.items, failureKey(source, id))
		s.mu.Unlock()
		return false
	}
	return true
}

func (s *failureStore) add(source, id string) {
	s.mu.Lock()
	s.items[failureKey(source, id)] = time.Now().Add(s.ttl)
	// 简单清理：超过 5000 条时删掉已过期的，避免长期运行内存缓慢增长。
	if len(s.items) > 5000 {
		now := time.Now()
		for k, exp := range s.items {
			if now.After(exp) {
				delete(s.items, k)
			}
		}
	}
	s.mu.Unlock()
}

// feedbackHandler 实现 POST /api/play-feedback
type feedbackHandler struct{ store *failureStore }

func (h *feedbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source string `json:"source"`
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	if body.Source == "" || body.ID == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(nil))
		return
	}
	h.store.add(body.Source, body.ID)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}
