package httpx

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// rateWindow 是限流的时间基准：配置值按「每分钟」给出。
const rateWindow = time.Minute

// 不参与限流的路径。
//
//   - /api/cover：列表滚动时每首歌一张图，几十张并发是正常行为；
//   - /api/stream：音频长连接，一个连接可能占几分钟甚至更久；
//   - /livez、/player：探针与本地自检页，不含数据也不鉴权。
//
// 前两类被限流会直接毁掉播放体验，所以宁可少一层防护也不能拦。
var rateLimitExempt = []string{
	"/livez",
	"/player",
	"/api/cover",
	"/api/stream",
}

// RateLimit 按「客户端 IP + 令牌」限流。perMin <= 0 表示关闭。
//
// 用令牌桶而不是固定窗口：固定窗口会在窗口边界放行两倍流量，
// 令牌桶按秒匀速补充，对手机端短时突发更友好。
func RateLimit(perMin int) Middleware {
	limiter := newRateLimiter(perMin, time.Now)
	return limiter.middleware
}

type rateLimiter struct {
	perMin  int
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	// lastSweep 记录上次清理时间，避免每个请求都全表扫描。
	lastSweep time.Time
	// now 便于单测注入时钟。
	now func() time.Time
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(perMin int, now func() time.Time) *rateLimiter {
	return &rateLimiter{
		perMin:  perMin,
		buckets: make(map[string]*tokenBucket),
		now:     now,
	}
}

func (l *rateLimiter) middleware(next http.Handler) http.Handler {
	if l.perMin <= 0 {
		// 关闭限流时直接透传，连路径判断都不做。
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isRateLimitExempt(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if !l.allow(rateKey(r)) {
			WriteError(w, r, ErrRateLimited)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isRateLimitExempt(p string) bool {
	for _, prefix := range rateLimitExempt {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

// rateKey 组合 IP 与令牌指纹。
//
// 不把令牌原文当 map key：内存里的长期字符串越多，
// 一旦有 core dump 泄漏面就越大；只取哈希前 8 字节足够区分。
func rateKey(r *http.Request) string {
	ip := clientIP(r)
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return ip + "|anon"
	}
	sum := sha256.Sum256([]byte(auth))
	return ip + "|" + hex.EncodeToString(sum[:8])
}

func (l *rateLimiter) allow(key string) bool {
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	l.sweepLocked(now)

	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: float64(l.perMin), last: now}
		l.buckets[key] = b
	}

	// 按经过的秒数补充令牌，封顶为每分钟额度。
	refill := now.Sub(b.last).Seconds() * float64(l.perMin) / rateWindow.Seconds()
	b.tokens = math.Min(float64(l.perMin), b.tokens+refill)
	b.last = now

	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// sweepLocked 定期删除闲置超过 3 个窗口的桶。
//
// 不能只靠「每次都建桶」：1 核小机器长期运行，
// 成千上万个一次性 IP 会让 map 只增不减。
func (l *rateLimiter) sweepLocked(now time.Time) {
	if now.Sub(l.lastSweep) < rateWindow {
		return
	}
	l.lastSweep = now
	cutoff := now.Add(-3 * rateWindow)
	for k, b := range l.buckets {
		if b.last.Before(cutoff) {
			delete(l.buckets, k)
		}
	}
}
