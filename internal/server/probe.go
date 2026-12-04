package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// 探测结论只有三种。刻意把 dead 和 unknown 分开：
//   - dead 是「上游明确说没音源，换源也没找到」，可以放心标灰、自动跳过；
//   - unknown 是限流、弱网、超时这类临时问题，标死会让用户当天再也点不进去。
//
// 混淆这两者的代价是不对称的：多等一次只是慢，误标「不能播」是功能不可用。
const (
	probeOK      = "ok"
	probeDead    = "dead"
	probeUnknown = "unknown"
)

const (
	// 单批上限。App 一屏通常 20~30 首，50 足够覆盖，也挡住误用。
	probeMaxBatch = 50
	// 并发上限。网关跑在 1 核小机器上，每首探测又要打一次媒体地址，
	// 并发再高只会把上游和 NAS 一起拖慢。
	probeWorkers = 4
	// 单曲预算。上游 inspect 内部对媒体请求是 4 秒超时，留点余量。
	probePerTrack = 8 * time.Second
	// 整批预算。到点没探完的按 unknown 返回，App 下次打开再补，
	// 不能让一个歌单把 App 的请求挂到客户端超时。
	probeBudget = 25 * time.Second

	// 可播结论的保留时间。音源地址本身有时效，但我们缓存的是「这首歌能不能播」，
	// 半天内基本不变，重探一次要 1~4 秒，不值得每次都做。
	probeOKTTL = 12 * time.Hour
	// 不可播结论留短一些：平台补源、重新上架都可能让昨天的死歌活过来，
	// 用户也会想「再试一次」。
	probeDeadTTL = 6 * time.Hour
	// 缓存条数上限。超过就清过期的，再不行丢最旧的，防止长期运行吃内存。
	probeCacheLimit = 8000
)

// probeEntry 是缓存里的一条结论。
type probeEntry struct {
	State        string
	Reason       string
	Bitrate      string
	Inspect      inspectResult
	Playable     *playParams // 最终可播参数；换过源时与请求的不同
	SwitchedFrom string
	Expires      time.Time
}

// probeCache 缓存批量探测的结论，避免每次打开同一个歌单都整页重探。
//
// 只放内存：探测成本是「上游解析 + 一次媒体请求」，网关重启后重探可以接受，
// 换来的好处是不用管磁盘格式和清理策略。
type probeCache struct {
	mu     sync.RWMutex
	items  map[string]probeEntry
	okTTL  time.Duration
	badTTL time.Duration
}

func newProbeCache(okTTL, badTTL time.Duration) *probeCache {
	return &probeCache{
		items:  map[string]probeEntry{},
		okTTL:  okTTL,
		badTTL: badTTL,
	}
}

func probeKey(source, id string) string { return source + ":" + id }

func (c *probeCache) get(source, id string) (probeEntry, bool) {
	if c == nil {
		return probeEntry{}, false
	}
	key := probeKey(source, id)
	c.mu.RLock()
	entry, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		return probeEntry{}, false
	}
	if time.Now().After(entry.Expires) {
		c.mu.Lock()
		delete(c.items, key)
		c.mu.Unlock()
		return probeEntry{}, false
	}
	return entry, true
}

func (c *probeCache) put(source, id string, entry probeEntry) {
	if c == nil || entry.State == probeUnknown {
		return
	}
	ttl := c.okTTL
	if entry.State == probeDead {
		ttl = c.badTTL
	}
	entry.Expires = time.Now().Add(ttl)

	c.mu.Lock()
	c.items[probeKey(source, id)] = entry
	if len(c.items) > probeCacheLimit {
		now := time.Now()
		for k, v := range c.items {
			if now.After(v.Expires) {
				delete(c.items, k)
			}
		}
	}
	c.mu.Unlock()
}

// ---- 接口 ----

type probeSong struct {
	Source   string `json:"source"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Artist   string `json:"artist"`
	Album    string `json:"album"`
	Duration int    `json:"duration"`
	Extra    string `json:"extra"`
}

type probeRequest struct {
	Songs []probeSong `json:"songs"`
	// Force 跳过缓存重探。用户在列表里主动点「重新检测」时用。
	Force bool `json:"force"`
}

type probePlayable struct {
	Source string `json:"source"`
	ID     string `json:"id"`
}

type probeResult struct {
	State    string         `json:"state"` // ok / dead / unknown
	Reason   string         `json:"reason,omitempty"`
	Bitrate  string         `json:"bitrate,omitempty"`
	Cached   bool           `json:"cached,omitempty"`
	Playable *probePlayable `json:"playable,omitempty"`
	// SwitchedFrom 非空表示原平台没源，播放会换到 playable 指向的平台。
	SwitchedFrom string `json:"switchedFrom,omitempty"`
}

func (e probeEntry) result(cached bool) probeResult {
	out := probeResult{
		State:        e.State,
		Reason:       e.Reason,
		Bitrate:      e.Bitrate,
		Cached:       cached,
		SwitchedFrom: e.SwitchedFrom,
	}
	if e.Playable != nil {
		out.Playable = &probePlayable{Source: e.Playable.Source, ID: e.Playable.ID}
	}
	return out
}

// probeHandler 实现 POST /api/tracks/probe
//
// 一次问一批歌「到底能不能播」，结论给 App 用于列表标记与自动跳过。
// 单曲探测在 /api/play 里是同步等待；列表要的是「先标记、后播放」，
// 所以必须批量 + 限并发，并且把结论缓存住。
type probeHandler struct {
	resolver *resolver
	cache    *probeCache
}

func (h *probeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body probeRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	if len(body.Songs) == 0 {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(errors.New("songs 不能为空")))
		return
	}
	if len(body.Songs) > probeMaxBatch {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(
			fmt.Errorf("单批最多 %d 首，收到 %d 首", probeMaxBatch, len(body.Songs))))
		return
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), probeBudget)
	defer cancel()

	results := make(map[string]probeResult, len(body.Songs))
	var mu sync.Mutex

	// 先去重、再查缓存，只有真需要探的才进队列——缓存命中在整页重开时很常见。
	type job struct {
		key  string
		song probeSong
	}
	jobs := make([]job, 0, len(body.Songs))
	seen := make(map[string]bool, len(body.Songs))
	for _, s := range body.Songs {
		s.Source = strings.TrimSpace(s.Source)
		s.ID = strings.TrimSpace(s.ID)
		if s.Source == "" || s.ID == "" {
			continue
		}
		key := probeKey(s.Source, s.ID)
		if seen[key] {
			continue
		}
		seen[key] = true
		if !body.Force {
			if entry, ok := h.cache.get(s.Source, s.ID); ok {
				results[key] = entry.result(true)
				continue
			}
		}
		jobs = append(jobs, job{key: key, song: s})
	}
	if len(seen) == 0 {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(
			errors.New("songs 里没有有效的 source/id")))
		return
	}

	if len(jobs) > 0 {
		queue := make(chan job)
		var wg sync.WaitGroup
		for i := 0; i < probeWorkers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range queue {
					entry := h.probeOne(ctx, j.song)
					if entry.State != probeUnknown {
						h.cache.put(j.song.Source, j.song.ID, entry)
					}
					mu.Lock()
					results[j.key] = entry.result(false)
					mu.Unlock()
				}
			}()
		}
		for _, j := range jobs {
			queue <- j
		}
		close(queue)
		wg.Wait()
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"results":   results,
		"elapsedMs": time.Since(start).Milliseconds(),
	})
}

// probeOne 判断一首歌能否播放。
//
// 和 /api/play 走同一套 resolver，保证「列表说能播」与「点了真能播」一致。
// 差别只有一处：inspect 明确说「可重试」时不下结论，因为那是限流或弱网，
// 不代表这首歌没源。
func (h *probeHandler) probeOne(ctx context.Context, song probeSong) probeEntry {
	p := playParams{
		Source:   song.Source,
		ID:       song.ID,
		Name:     song.Name,
		Artist:   song.Artist,
		Album:    song.Album,
		Duration: song.Duration,
		Extra:    song.Extra,
	}

	ins, err := h.resolver.inspect(ctx, p)
	if err != nil {
		return probeEntry{State: probeUnknown, Reason: reasonOf(err)}
	}
	if ins.Valid {
		return probeEntry{
			State:    probeOK,
			Bitrate:  ins.Bitrate,
			Inspect:  ins,
			Playable: &p,
		}
	}
	if ins.Retryable {
		return probeEntry{State: probeUnknown, Reason: ins.Reason}
	}

	// 原平台明确没源，试一次换源。找不到才判死——
	// 播放链路上本来就会换源，这里不试会误标大量其实能播的歌。
	best, _, switchErr := h.resolver.bestSwitch(ctx, p)
	if switchErr != nil {
		if isUnplayable(switchErr) {
			return probeEntry{State: probeDead, Reason: ins.Reason}
		}
		return probeEntry{State: probeUnknown, Reason: reasonOf(switchErr)}
	}
	bestIns, err := h.resolver.inspect(ctx, best)
	if err != nil {
		return probeEntry{State: probeUnknown, Reason: reasonOf(err)}
	}
	if !bestIns.Valid {
		if bestIns.Retryable {
			return probeEntry{State: probeUnknown, Reason: bestIns.Reason}
		}
		return probeEntry{State: probeDead, Reason: bestIns.Reason}
	}
	return probeEntry{
		State:        probeOK,
		Bitrate:      bestIns.Bitrate,
		Inspect:      bestIns,
		Playable:     &best,
		SwitchedFrom: p.Source,
	}
}
