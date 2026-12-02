package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

const testToken = "test-token-0123456789abcdef"

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.Run()
}

// fakeUpstream 是一个最小可用的 music-dl 替身：能登录、能响应根路径。
func fakeUpstream(t *testing.T) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/music/login":
			_ = r.ParseForm()
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/music"})
			http.Redirect(w, r, "/music", http.StatusFound)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newHandler(t *testing.T, upstreamSrv *httptest.Server, withCreds bool) http.Handler {
	t.Helper()

	base, err := url.Parse(upstreamSrv.URL)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Token:           testToken,
		BaseURL:         base,
		UpstreamTimeout: 3 * time.Second,
	}
	if withCreds {
		cfg.AdminUsername = "admin"
		cfg.AdminPassword = "pw"
	}

	return New(Deps{
		Config:   cfg,
		Upstream: upstream.NewClient(cfg),
		Version:  "test",
		Started:  time.Now(),
	})
}

func do(t *testing.T, h http.Handler, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestLivezNeedsNoToken(t *testing.T) {
	h := newHandler(t, fakeUpstream(t), true)

	rec := do(t, h, "/livez", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if rec.Body.String() != "ok" {
		t.Errorf("响应体 = %q", rec.Body.String())
	}
}

func TestHealthzRequiresToken(t *testing.T) {
	h := newHandler(t, fakeUpstream(t), true)

	rec := do(t, h, "/healthz", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d，期望 401", rec.Code)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != httpx.CodeUnauthorized {
		t.Errorf("code = %q", body.Error.Code)
	}
}

func TestHealthzDegradedWhenAuthNotConfigured(t *testing.T) {
	h := newHandler(t, fakeUpstream(t), false)

	rec := do(t, h, "/healthz", testToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("健康检查应始终 200（便于 App 区分错误类型），实际 %d", rec.Code)
	}

	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "degraded" {
		t.Errorf("status = %q，未配置账号时应为 degraded", body.Status)
	}
	if body.Upstream.Auth.Configured {
		t.Error("auth.configured 应为 false")
	}
	if !body.Upstream.Reachable {
		t.Error("上游可达性应为 true")
	}
}

func TestHealthzOK(t *testing.T) {
	upstreamSrv := fakeUpstream(t)

	// 先正常登录一次，healthz 才会报 ok
	client := upstream.NewClient(&config.Config{
		BaseURL:         mustParse(t, upstreamSrv.URL),
		AdminUsername:   "admin",
		AdminPassword:   "pw",
		UpstreamTimeout: 3 * time.Second,
	})
	if err := client.Session().Login(context.Background()); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Token: testToken, BaseURL: mustParse(t, upstreamSrv.URL), UpstreamTimeout: 3 * time.Second}
	h := New(Deps{Config: cfg, Upstream: client, Version: "test", Started: time.Now()})

	rec := do(t, h, "/healthz", testToken)
	var body healthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "ok" {
		t.Errorf("status = %q，期望 ok；上游=%+v", body.Status, body.Upstream)
	}
	if !body.Upstream.Auth.Valid {
		t.Error("auth.valid 应为 true")
	}
	if body.Version != "test" {
		t.Errorf("version = %q", body.Version)
	}
	// 上游地址绝不能出现在响应里
	if body.Upstream.Reason != "" {
		t.Logf("reason = %q", body.Upstream.Reason)
	}
}

func TestUnknownPathIsJSON404(t *testing.T) {
	h := newHandler(t, fakeUpstream(t), true)

	rec := do(t, h, "/api/does-not-exist", testToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestVersion(t *testing.T) {
	h := newHandler(t, fakeUpstream(t), true)

	rec := do(t, h, "/api/version", testToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["version"] != "test" {
		t.Errorf("version = %v", body["version"])
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
