package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

const (
	testUser = "admin"
	testPass = "s3cret-pass"
)

// fakeMusicDL 模拟 music-dl 的登录行为。
//
// 关键点：登录成功与失败都是 302（真实站点就是这样），
// 唯一区别是 Location 指向 /music 还是 /music/login。
type fakeMusicDL struct {
	mu sync.Mutex

	sessions map[string]struct{} // cookie 值集合
	attempts int

	issueCookie bool   // false 用于模拟"200 但没建会话"的异常站点
	authStyle   string // "redirect"（网页风格）或 "401"（API 风格）
}

func newFake() *fakeMusicDL {
	return &fakeMusicDL{
		sessions:    map[string]struct{}{},
		issueCookie: true,
		authStyle:   "redirect",
	}
}

func (f *fakeMusicDL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/music/login":
		f.handleLogin(w, r)
	case "/music/secure":
		f.handleSecure(w, r)
	case "/music/redirect-ok":
		// 正常的业务跳转，不带 login 字样，不能被误判成登录失效
		w.Header().Set("Location", "/music")
		w.WriteHeader(http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeMusicDL) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.attempts++
	attempt := f.attempts
	f.mu.Unlock()

	if r.PostFormValue("username") != testUser || r.PostFormValue("password") != testPass {
		http.Redirect(w, r, "/music/login", http.StatusFound)
		return
	}

	if !f.issueCookie {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>login form again</html>"))
		return
	}

	token := fmt.Sprintf("tok-%d", attempt)
	f.mu.Lock()
	f.sessions[token] = struct{}{}
	f.mu.Unlock()

	// Path 故意设成 /music，用来验证网关查 cookie 时用的探测路径是对的。
	http.SetCookie(w, &http.Cookie{Name: "session", Value: token, Path: "/music"})
	http.Redirect(w, r, "/music", http.StatusFound)
}

func (f *fakeMusicDL) handleSecure(w http.ResponseWriter, r *http.Request) {
	if !f.authenticated(r) {
		if f.authStyle == "401" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"login required"}`))
			return
		}
		http.Redirect(w, r, "/music/login", http.StatusFound)
		return
	}
	_, _ = w.Write([]byte("secret"))
}

func (f *fakeMusicDL) authenticated(r *http.Request) bool {
	c, err := r.Cookie("session")
	if err != nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.sessions[c.Value]
	return ok
}

func (f *fakeMusicDL) loginCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts
}

// expire 清空服务端会话，模拟上游重启或会话过期。
func (f *fakeMusicDL) expire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = map[string]struct{}{}
}

func startFake(t *testing.T, configure func(*fakeMusicDL)) (*fakeMusicDL, *Client) {
	t.Helper()

	f := newFake()
	if configure != nil {
		configure(f)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	c := NewClient(&config.Config{
		BaseURL:         base,
		AdminUsername:   testUser,
		AdminPassword:   testPass,
		UpstreamTimeout: 3 * time.Second,
	})
	return f, c
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体失败: %v", err)
	}
	return string(b)
}

func TestLoginSuccess(t *testing.T) {
	f, c := startFake(t, nil)

	if err := c.Session().Login(context.Background()); err != nil {
		t.Fatalf("登录应成功: %v", err)
	}
	st := c.Session().State()
	if !st.Valid {
		t.Fatal("登录成功后 State().Valid 应为 true")
	}
	if st.LastLoginAt == nil {
		t.Error("LastLoginAt 应有值")
	}
	if f.loginCount() != 1 {
		t.Errorf("登录次数 = %d，期望 1", f.loginCount())
	}

	// 登录后拿到的 cookie 必须能直接用于业务请求
	resp, err := c.Get(context.Background(), "/music/secure", nil)
	if err != nil {
		t.Fatalf("业务请求失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", resp.StatusCode)
	}
	if body := readAll(t, resp); body != "secret" {
		t.Errorf("响应体 = %q", body)
	}
}

func TestLoginWrongPassword(t *testing.T) {
	_, c := startFake(t, nil)
	c.session.pass = "wrong"

	err := c.Session().Login(context.Background())
	if err == nil {
		t.Fatal("密码错误时登录应失败")
	}
	e, ok := httpx.As(err)
	if !ok {
		t.Fatalf("错误应带网关错误码，实际 %T: %v", err, err)
	}
	if e.Code != httpx.CodeUpstreamAuthFailed {
		t.Errorf("错误码 = %q，期望 %q", e.Code, httpx.CodeUpstreamAuthFailed)
	}

	st := c.Session().State()
	if st.Valid {
		t.Error("登录失败后 Valid 应为 false")
	}
	if st.LastError == "" {
		t.Error("登录失败后应记录原因")
	}
	// 错误信息不能带出上游地址或密码
	if strings.Contains(st.LastError, testPass) || strings.Contains(st.LastError, "127.0.0.1") {
		t.Errorf("错误信息泄漏了敏感内容: %s", st.LastError)
	}
}

func TestLoginWithoutCookieIsFailure(t *testing.T) {
	_, c := startFake(t, func(f *fakeMusicDL) { f.issueCookie = false })

	// 上游返回 200 却没建会话，这种情况不能当成成功，
	// 否则后面每个写操作都要靠 401 才发现问题。
	err := c.Session().Login(context.Background())
	if err == nil {
		t.Fatal("没有会话 Cookie 时应判定登录失败")
	}
	if c.Session().State().Valid {
		t.Error("Valid 应为 false")
	}
}

func TestAutoReloginOnRedirect(t *testing.T) {
	f, c := startFake(t, nil)
	ctx := context.Background()

	if err := c.Session().Login(ctx); err != nil {
		t.Fatal(err)
	}

	f.expire()

	resp, err := c.Get(ctx, "/music/secure", nil)
	if err != nil {
		t.Fatalf("应自动重登并成功，实际报错: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", resp.StatusCode)
	}
	readAll(t, resp)

	if f.loginCount() != 2 {
		t.Errorf("登录次数 = %d，期望 2（初始 1 次 + 失效后 1 次）", f.loginCount())
	}
	if !c.Session().State().Valid {
		t.Error("重登成功后应标记有效")
	}
}

func TestAutoReloginOn401(t *testing.T) {
	f, c := startFake(t, func(f *fakeMusicDL) { f.authStyle = "401" })
	ctx := context.Background()

	if err := c.Session().Login(ctx); err != nil {
		t.Fatal(err)
	}
	f.expire()

	resp, err := c.Get(ctx, "/music/secure", nil)
	if err != nil {
		t.Fatalf("401 也应触发重登: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", resp.StatusCode)
	}
	readAll(t, resp)
}

func TestRedirectToNonLoginIsNotAuthFailure(t *testing.T) {
	f, c := startFake(t, nil)
	ctx := context.Background()

	if err := c.Session().Login(ctx); err != nil {
		t.Fatal(err)
	}
	before := f.loginCount()

	resp, err := c.Get(ctx, "/music/redirect-ok", nil)
	if err != nil {
		t.Fatalf("普通跳转不应报错: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		t.Errorf("状态码 = %d，期望原样返回 302 给上层处理", resp.StatusCode)
	}
	if f.loginCount() != before {
		t.Error("普通跳转不应触发重新登录")
	}
}

func TestConcurrentReauthLogsInOnce(t *testing.T) {
	f, c := startFake(t, nil)
	ctx := context.Background()

	if err := c.Session().Login(ctx); err != nil {
		t.Fatal(err)
	}
	f.expire()
	before := f.loginCount()

	// 20 个请求同时撞上失效会话，只应产生一次登录请求。
	const n = 20
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := c.Get(ctx, "/music/secure", nil)
			if err != nil {
				errCh <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("状态码 %d", resp.StatusCode)
			}
		}()
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("并发请求失败: %v", err)
	}

	if got := f.loginCount() - before; got != 1 {
		t.Errorf("重登次数 = %d，期望 1", got)
	}
}

func TestBadPasswordDoesNotHammerUpstream(t *testing.T) {
	f, c := startFake(t, nil)
	c.session.pass = "wrong"
	ctx := context.Background()

	if err := c.Session().Login(ctx); err == nil {
		t.Fatal("密码错误应失败")
	}
	if f.loginCount() != 1 {
		t.Fatalf("首次登录次数 = %d", f.loginCount())
	}

	// 冷却期内再请求，不能再去撞上游
	for i := 0; i < 5; i++ {
		if err := c.Session().Refresh(ctx, c.Session().Epoch()); err == nil {
			t.Fatal("冷却期内不应成功")
		}
	}
	if f.loginCount() != 1 {
		t.Errorf("冷却期内登录次数 = %d，期望仍为 1", f.loginCount())
	}
}

func TestProbe(t *testing.T) {
	_, c := startFake(t, nil)

	r := c.Probe(context.Background())
	if !r.Reachable {
		t.Fatalf("上游应可达: %v", r.Err)
	}
}

func TestProbeUnreachable(t *testing.T) {
	// 指向一个已经关闭的端口
	srv := httptest.NewServer(http.NotFoundHandler())
	base, _ := url.Parse(srv.URL)
	srv.Close()

	c := NewClient(&config.Config{
		BaseURL:         base,
		UpstreamTimeout: 300 * time.Millisecond,
	})

	r := c.Probe(context.Background())
	if r.Reachable {
		t.Fatal("端口已关闭时应判定不可达")
	}
	if e, ok := httpx.As(r.Err); !ok || e.Code != httpx.CodeUpstreamUnreachable {
		t.Errorf("错误码应归一化为 upstream_unreachable，实际 %v", r.Err)
	}
}
