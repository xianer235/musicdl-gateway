package server

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// autoSaveTTL 是同一首曲目的入队冷却时间。
	// 用户反复点同一首歌很正常，但每次都提交一次入队没有意义，
	// 上游去重也要走一遍磁盘查询。
	autoSaveTTL = 10 * time.Minute

	// autoSaveMaxEntries 是去重表的上限。1 核小机器上长期运行，
	// 不能让 map 随听歌历史无限增长；超过后按 TTL 清一遍。
	autoSaveMaxEntries = 1024
)

// enqueueQueue 是 C2 入队能力的子集，抽出来便于单测注入假队列。
type enqueueQueue interface {
	enqueueSongs(ctx context.Context, songs []downloadSong) (added, skipped int, requestID string, err error)
}

// autoSaver 实现 C7：点播成功后在后台把曲目加入下载队列。
//
// 所有失败都只写日志：自动入库是附赠能力，绝不能影响播放响应。
type autoSaver struct {
	queue enqueueQueue

	mu   sync.Mutex
	seen map[string]time.Time
	ttl  time.Duration
	now  func() time.Time // 便于单测推进时间
}

func newAutoSaver(queue enqueueQueue) *autoSaver {
	return &autoSaver{
		queue: queue,
		seen:  make(map[string]time.Time),
		ttl:   autoSaveTTL,
		now:   time.Now,
	}
}

// trigger 尝试入队。先占位再起 goroutine：
// 同一曲目的并发点播只会有一个真正提交，去重判断不依赖上游。
func (a *autoSaver) trigger(requestID string, p playParams) {
	key := p.Source + ":" + p.ID
	if !a.claim(key) {
		return
	}
	go a.save(requestID, p)
}

func (a *autoSaver) claim(key string) bool {
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()

	if at, ok := a.seen[key]; ok && now.Sub(at) < a.ttl {
		return false
	}
	a.seen[key] = now
	if len(a.seen) > autoSaveMaxEntries {
		a.pruneLocked(now)
	}
	return true
}

func (a *autoSaver) pruneLocked(now time.Time) {
	for k, at := range a.seen {
		if now.Sub(at) >= a.ttl {
			delete(a.seen, k)
		}
	}
}

func (a *autoSaver) save(requestID string, p playParams) {
	// 后台 goroutine 的 panic 会直接带走整个进程，兜一层保证播放不受牵连。
	defer func() {
		if v := recover(); v != nil {
			slog.Error("自动入库 panic",
				"requestId", requestID,
				"source", p.Source,
				"id", p.ID,
				"panic", v,
			)
		}
	}()

	// 不能复用请求的 ctx：handler 返回后它就被取消了。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	song := downloadSong{
		ID:     p.ID,
		Source: p.Source,
		Name:   p.Name,
		Artist: p.Artist,
		Album:  p.Album,
		Cover:  originalCoverURL(p.Cover),
		Extra:  p.Extra,
	}
	if _, _, _, err := a.queue.enqueueSongs(ctx, []downloadSong{song}); err != nil {
		slog.Warn("自动入库失败",
			"requestId", requestID,
			"source", p.Source,
			"id", p.ID,
			"err", err,
		)
		return
	}
	slog.Info("自动入库已提交",
		"requestId", requestID,
		"source", p.Source,
		"id", p.ID,
		"name", p.Name,
	)
}
