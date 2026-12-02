package upstream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// 登录相关常量。
const (
	loginPath = "/music/login"

	// 用 /music/ 而不是根路径查 cookie：cookie 若带 Path=/music，
	// 以 "/" 查询在 RFC6265 的路径匹配规则下拿不到它。
	cookieProbePath = "/music/"

	bootstrapInterval = 60 * time.Second
)

// 登录失败后的退避序列。宁可慢一点也不能反复拿错密码去撞上游。
var loginBackoff = []time.Duration{
	30 * time.Second,
	1 * time.Minute,
	2 * time.Minute,
	4 * time.Minute,
	5 * time.Minute,
}

var (
	errBadCredentials = errors.New("上游拒绝了账号密码")
	errNoCookie       = errors.New("登录返回成功但没拿到会话 Cookie")
	errNotConfigured  = errors.New("未配置上游管理员账号")
)

// Session 维护 music-dl 的管理员登录态。
//
// 判定方式说明（重要）：
// music-dl 没有提供"校验当前登录是否有效"的只读接口，唯一能确认凭据正确的时机
// 就是登录请求本身。所以这里采用"登录结果 + 实际请求反馈"的被动判定：
//   - 登录返回非登录页且拿到 Cookie → 认为有效；
//   - 任何业务请求收到 401/302→登录页 → 认为失效，重登一次；
//   - 重登后仍失效 → 标记无效，直到下次重登成功。
//
// /healthz 里如实展示这个判定依据，不假装"已验证"。
type Session struct {
	mu sync.Mutex

	base *url.URL
	hc   *http.Client
	jar  http.CookieJar

	user       string
	pass       string
	configured bool

	// epoch 在每次登录尝试（无论成败）后自增。
	// 并发请求各自带着"发起请求时看到的 epoch"来申请重登：
	// epoch 变了说明别人已经处理过，本次只需重试，不重复登录。
	epoch uint64

	valid       bool
	lastLogin   time.Time
	lastErr     error
	failures    int
	nextAttempt time.Time
}

func newSession(base *url.URL, hc *http.Client, jar http.CookieJar, user, pass string) *Session {
	return &Session{
		base:       base,
		hc:         hc,
		jar:        jar,
		user:       user,
		pass:       pass,
		configured: user != "" && pass != "",
	}
}

// State 是登录态的对外快照，供 /healthz 序列化。
type State struct {
	Configured  bool       `json:"configured"`
	Valid       bool       `json:"valid"`
	LastLoginAt *time.Time `json:"lastLoginAt"`
	LastError   string     `json:"lastError,omitempty"`
	RetryAfter  *time.Time `json:"retryAfter,omitempty"`
}

// State 返回当前登录态快照。
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := State{Configured: s.configured, Valid: s.valid}
	if !s.lastLogin.IsZero() {
		t := s.lastLogin
		st.LastLoginAt = &t
	}
	if s.lastErr != nil {
		st.LastError = s.lastErr.Error()
	}
	if s.valid {
		// 有效时清掉错误信息，避免展示已经过期的失败原因。
		st.LastError = ""
	}
	if !s.nextAttempt.IsZero() && time.Now().Before(s.nextAttempt) {
		t := s.nextAttempt
		st.RetryAfter = &t
	}
	return st
}

// Epoch 返回当前登录代次，调用方在发起上游请求前取一次。
func (s *Session) Epoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// Refresh 在检测到登录态失效后调用，必要时执行一次登录。
//
// seenEpoch 是调用方发起那个失败请求时看到的代次：
// 如果现在已经不同，说明并发的其他请求已经重登过，本次重试即可，不必重复登录。
// 处于失败冷却期时直接返回上次的错误，避免用错误密码反复撞上游。
func (s *Session) Refresh(ctx context.Context, seenEpoch uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.configured {
		return httpx.ErrUpstreamAuthFailed.Wrap(errNotConfigured)
	}
	if s.epoch != seenEpoch {
		return nil
	}

	now := time.Now()
	if now.Before(s.nextAttempt) {
		if s.lastErr != nil {
			return s.lastErr
		}
		return httpx.ErrUpstreamAuthFailed.Wrap(errors.New("登录失败冷却中"))
	}
	return s.loginLocked(ctx)
}

// Login 强制登录一次（忽略去重窗口），供启动阶段使用。
func (s *Session) Login(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.configured {
		return httpx.ErrUpstreamAuthFailed.Wrap(errNotConfigured)
	}
	return s.loginLocked(ctx)
}

// MarkInvalid 由调用方在"重登后依旧被上游拒绝"时调用，保证 healthz 立即变红。
func (s *Session) MarkInvalid(cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.valid = false
	if cause != nil {
		s.lastErr = httpx.ErrUpstreamAuthFailed.Wrap(cause)
	}
}

// loginLocked 执行登录。调用方必须已持有 s.mu。
func (s *Session) loginLocked(ctx context.Context) error {
	// 成败都推进代次：失败也算"已尝试过"，让阻塞在同一批 401 上的请求
	// 直接去重试而不是再打一次登录接口。
	defer func() { s.epoch++ }()

	form := url.Values{
		"username": {s.user},
		"password": {s.pass},
		"next":     {"/music"},
	}
	u := *s.base
	u.Path = loginPath

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return httpx.ErrInternal.Wrap(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// 不要跟随重定向：登录成功/失败都是 302，跟随之后就分不清了。
	req.Header.Set("Accept", "text/html")

	start := time.Now()
	resp, err := s.hc.Do(req)
	if err != nil {
		e := classify(ctx, err)
		s.failLocked(e)
		slog.Warn("上游登录请求失败", "cause", err.Error())
		return e
	}
	defer discard(resp)

	if err := s.judgeLogin(resp); err != nil {
		s.failLocked(err)
		slog.Warn("上游登录被拒",
			"status", resp.StatusCode,
			"cause", err.Error(),
		)
		return err
	}

	s.valid = true
	s.lastLogin = time.Now()
	s.lastErr = nil
	s.failures = 0
	s.nextAttempt = time.Time{}

	slog.Info("上游登录成功", "durMs", time.Since(start).Milliseconds())
	return nil
}

// judgeLogin 判断登录是否真的成功。
//
// 顺序很重要：先看明确的失败信号（401/403、跳回登录页），再看有没有建立会话。
// 只看"状态码 200"是不够的 —— 不少实现会用 200 直接把登录页重新渲染出来。
func (s *Session) judgeLogin(resp *http.Response) error {
	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return httpx.ErrUpstreamAuthFailed.Wrap(fmt.Errorf("%w（HTTP %d）", errBadCredentials, resp.StatusCode))
	case resp.StatusCode >= 500:
		return httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("登录接口返回 HTTP %d", resp.StatusCode))
	case resp.StatusCode >= 400:
		return httpx.ErrUpstreamAuthFailed.Wrap(fmt.Errorf("登录接口返回 HTTP %d", resp.StatusCode))
	}

	if loc := resp.Header.Get("Location"); loc != "" && isLoginLocation(loc) {
		return httpx.ErrUpstreamAuthFailed.Wrap(errBadCredentials)
	}

	if !s.hasCookie() {
		return httpx.ErrUpstreamAuthFailed.Wrap(errNoCookie)
	}
	return nil
}

func (s *Session) hasCookie() bool {
	probe := *s.base
	probe.Path = cookieProbePath
	return len(s.jar.Cookies(&probe)) > 0
}

func (s *Session) failLocked(err error) {
	s.valid = false
	s.lastErr = err
	s.failures++

	idx := s.failures - 1
	if idx >= len(loginBackoff) {
		idx = len(loginBackoff) - 1
	}
	if idx < 0 {
		idx = 0
	}
	s.nextAttempt = time.Now().Add(loginBackoff[idx])
}

// Bootstrap 在启动时登录，失败则按间隔重试，直到成功或进程退出。
//
// 放在后台跑而不是阻塞启动：compose 里网关可能比 music-dl 先起来，
// 阻塞启动会让容器一直不 ready，反而不利于排查。
func (s *Session) Bootstrap(ctx context.Context) {
	if !s.configured {
		slog.Warn("未配置上游管理员账号，下载类接口将返回 503",
			"需要设置", "MUSICDL_ADMIN_USERNAME / MUSICDL_ADMIN_PASSWORD")
		return
	}

	for {
		// 传当前 epoch 表示"这次一定要真的登录一次"；失败后循环记住新的代次，
		// 冷却期内不会重复请求上游。
		if err := s.Refresh(ctx, s.Epoch()); err == nil {
			return
		} else if ctx.Err() != nil {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(bootstrapInterval):
		}
	}
}

func isLoginLocation(loc string) bool {
	l := strings.ToLower(loc)
	return strings.Contains(l, "login") || strings.Contains(l, "signin")
}
