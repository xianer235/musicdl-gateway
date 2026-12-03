package httpx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
}

func hit(h http.Handler, path, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRateLimitBlocksAfterQuota(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	// 构造注入时钟的实例，让「瞬间打满」的测试不依赖真实时间。
	limiter := newRateLimiter(2, func() time.Time { return now })
	h := limiter.middleware(okHandler())

	for i := 0; i < 2; i++ {
		if rec := hit(h, "/api/search", "Bearer t"); rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次请求 = %d，期望 200", i+1, rec.Code)
		}
	}

	rec := hit(h, "/api/search", "Bearer t")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("超限状态码 = %d，期望 429", rec.Code)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != CodeRateLimited {
		t.Errorf("错误码 = %q，期望 %q", body.Error.Code, CodeRateLimited)
	}

	// 过了一分钟额度应恢复。
	now = now.Add(time.Minute)
	if rec := hit(h, "/api/search", "Bearer t"); rec.Code != http.StatusOK {
		t.Errorf("额度恢复后 = %d，期望 200", rec.Code)
	}
}

func TestRateLimitKeysByIPAndToken(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	limiter := newRateLimiter(1, func() time.Time { return now })
	h := limiter.middleware(okHandler())

	if rec := hit(h, "/api/search", "Bearer a"); rec.Code != http.StatusOK {
		t.Fatalf("首个请求 = %d", rec.Code)
	}
	// 换一个令牌应当是新桶。
	if rec := hit(h, "/api/search", "Bearer b"); rec.Code != http.StatusOK {
		t.Errorf("不同令牌被误拦：%d", rec.Code)
	}
	// 同令牌应当被拦。
	if rec := hit(h, "/api/search", "Bearer a"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("同令牌超限 = %d，期望 429", rec.Code)
	}
}

func TestRateLimitExemptPaths(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	limiter := newRateLimiter(1, func() time.Time { return now })
	h := limiter.middleware(okHandler())

	paths := []string{"/api/cover?url=x", "/api/stream/abc", "/livez", "/player"}
	for _, p := range paths {
		for i := 0; i < 5; i++ {
			if rec := hit(h, p, ""); rec.Code != http.StatusOK {
				t.Fatalf("%s 第 %d 次 = %d，排除路径不应被限流", p, i+1, rec.Code)
			}
		}
	}
}

func TestRateLimitDisabled(t *testing.T) {
	limiter := newRateLimiter(0, time.Now)
	h := limiter.middleware(okHandler())
	for i := 0; i < 50; i++ {
		if rec := hit(h, "/api/search", "Bearer t"); rec.Code != http.StatusOK {
			t.Fatalf("关闭限流后第 %d 次 = %d", i+1, rec.Code)
		}
	}
}

func TestRateLimitSweepsIdleBuckets(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	limiter := newRateLimiter(120, func() time.Time { return now })

	limiter.allow("1.2.3.4|a")
	if len(limiter.buckets) != 1 {
		t.Fatalf("桶数量 = %d，期望 1", len(limiter.buckets))
	}

	// 闲置超过 3 个窗口后，下一次请求会触发清理。
	now = now.Add(5 * time.Minute)
	limiter.allow("5.6.7.8|b")
	needle := "1.2.3.4|a"
	limiter.mu.Lock()
	_, exists := limiter.buckets[needle]
	limiter.mu.Unlock()
	if exists {
		t.Error("闲置桶应被清理")
	}
}
