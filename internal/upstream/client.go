// Package upstream 封装对 music-dl 的全部 HTTP 访问。
//
// 职责边界：
//   - 所有请求经同一个 http.Client，共享 Cookie Jar，登录态由 Session 维护；
//   - 上游返回"未登录"信号（401/403 或 302 到登录页）时，自动重登并重试一次；
//   - 上游的错误形态（连不上、超时、认证失效）在这里翻译成网关错误码，
//     上层 handler 不需要认识 net 包的错误。
package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// Client 是访问 music-dl 的唯一入口。
type Client struct {
	base    *url.URL
	hc      *http.Client
	session *Session
	timeout time.Duration
}

// Request 描述一次上游调用。
//
// Body 用 []byte 而不是 io.Reader：重试要求请求体可重放，
// 上游接口的 body 都很小（表单/JSON，上限 1MB），缓冲的成本可以忽略。
type Request struct {
	Method string
	Path   string      // 必须以 "/" 开头，例如 "/music/local_music"
	Query  url.Values  // 可为 nil
	Form   url.Values  // 非 nil 时按表单提交
	Body   []byte      // Form 为 nil 时按 JSON 提交
	Header http.Header // 需要透传的头（如 Range），可为 nil
}

// NewClient 构造上游客户端。
//
// 有意关闭自动重定向（CheckRedirect 返回 ErrUseLastResponse）：
// music-dl 是网页应用，未登录时用 302 跳到登录页而不是 401。
// 如果让 Go 自动跟随，我们只会看到一个 200 的登录页，无法识别"登录态失效"。
func NewClient(cfg *config.Config) *Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		// nil 选项下不会失败；真失败了 cookie 无法保存，登录态必然不可用。
		panic("初始化 cookie jar 失败: " + err.Error())
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	hc := &http.Client{
		Transport: transport,
		Jar:       jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	c := &Client{
		base:    cfg.BaseURL,
		hc:      hc,
		timeout: cfg.UpstreamTimeout,
	}
	c.session = newSession(cfg.BaseURL, hc, jar, cfg.AdminUsername, cfg.AdminPassword)
	return c
}

// Session 暴露登录态，供 /healthz 读取。
func (c *Client) Session() *Session { return c.session }

// BaseURL 返回上游根地址（只在日志与自检里用，不得出现在响应体里）。
func (c *Client) BaseURL() *url.URL { return c.base }

// Do 执行上游请求；遇到登录态失效会自动重登并重试一次。
//
// 注意：调用方必须关闭返回的 resp.Body。
// 默认超时只在 ctx 本身没有 deadline 时生效；将来做 B2 音频流代理时，
// 调用方应传入自己的超时（或取消），不要依赖这里的默认值。
func (c *Client) Do(ctx context.Context, r Request) (*http.Response, error) {
	// baseCtx 保持不被取消：第一次尝试的 cancel 只作用于它派生出的子 ctx，
	// 重试时以 baseCtx 为基础重新派生，否则第二次请求会立刻被取消。
	baseCtx := ctx
	ctx, cancel := c.applyTimeout(baseCtx)

	// 在发请求前取代次：若这次请求返回"未登录"时代次已变，
	// 说明并发的其他请求已经重登过，直接重试即可。
	seenEpoch := c.session.Epoch()

	resp, err := c.raw(ctx, r)
	if err != nil {
		cancel()
		return nil, err
	}
	if !c.isAuthFailure(resp) {
		return withCancel(resp, cancel), nil
	}

	slog.Debug("上游要求重新登录",
		"requestId", httpx.GetRequestID(ctx),
		"path", r.Path,
		"status", resp.StatusCode,
	)
	discard(resp)
	cancel()

	// 重登用独立的超时上下文：上面那个 ctx 已经 cancel 了，不能复用。
	reauthCtx, reauthCancel := c.applyTimeout(baseCtx)
	refreshErr := c.session.Refresh(reauthCtx, seenEpoch)
	reauthCancel()
	if refreshErr != nil {
		return nil, refreshErr
	}

	ctx, cancel = c.applyTimeout(baseCtx)
	resp, err = c.raw(ctx, r)
	if err != nil {
		cancel()
		return nil, err
	}
	if c.isAuthFailure(resp) {
		discard(resp)
		cancel()
		c.session.MarkInvalid(errors.New("重登后上游仍拒绝认证"))
		return nil, httpx.ErrUpstreamAuthFailed.Wrap(errors.New("重登后仍返回未登录"))
	}
	return withCancel(resp, cancel), nil
}

// Get 是 Do 的 GET 便捷封装。
func (c *Client) Get(ctx context.Context, p string, q url.Values) (*http.Response, error) {
	return c.Do(ctx, Request{Method: http.MethodGet, Path: p, Query: q})
}

// applyTimeout 在调用方没设 deadline 时套用默认上游超时。
func (c *Client) applyTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok || c.timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.timeout)
}

// raw 发一次请求，不做任何重试或登录处理。
func (c *Client) raw(ctx context.Context, r Request) (*http.Response, error) {
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}

	u := *c.base
	u.Path = cleanPath(r.Path)
	if r.Query != nil {
		u.RawQuery = r.Query.Encode()
	}

	var body io.Reader
	header := http.Header{}
	for k, vs := range r.Header {
		for _, v := range vs {
			header.Add(k, v)
		}
	}

	switch {
	case r.Form != nil:
		body = strings.NewReader(r.Form.Encode())
		header.Set("Content-Type", "application/x-www-form-urlencoded")
	case len(r.Body) > 0:
		body = bytes.NewReader(r.Body)
		if header.Get("Content-Type") == "" {
			header.Set("Content-Type", "application/json")
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, httpx.ErrInternal.Wrap(err)
	}
	req.Header = header
	// 把网关的 requestId 带给上游，排查时能一条链路串起来。
	if rid := httpx.GetRequestID(ctx); rid != "" {
		req.Header.Set(httpx.HeaderRequestID, rid)
	}
	// 不在这里设 Accept-Encoding：
	// Go 的 transport 只有在"自己加上 gzip 头"时才自动解压响应。
	// 一旦我们手动设了这个头，解压责任就落到调用方——阶段二解析 JSON 时
	// 就是踩了这个坑（gzip 魔数 0x1f 被当成 JSON 首个字符）。
	// 需要明文流的调用方（音频）会显式传 identity，那时 transport 按要求不压缩也不解压。

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, classify(ctx, err)
	}
	return resp, nil
}

// isAuthFailure 判断上游响应是否表示"当前没有登录态"。
//
// 两种形态都要覆盖：
//   - API 风格：401 / 403；
//   - 网页风格：302 跳到含 login/signin 的路径。
//
// 只看 Location 而不看 body，避免为了判断登录去读整页 HTML。
func (c *Client) isAuthFailure(resp *http.Response) bool {
	switch {
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return true
	case resp.StatusCode < 300 || resp.StatusCode >= 400:
		return false
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return false
	}
	u, err := c.base.Parse(loc)
	if err != nil {
		return false
	}
	p := strings.ToLower(u.Path)
	return strings.Contains(p, "login") || strings.Contains(p, "signin")
}

// ProbeResult 是上游可达性探测结果。
type ProbeResult struct {
	Reachable  bool
	StatusCode int
	Latency    time.Duration
	Err        error
}

// Probe 探测上游是否可达，用于 /healthz。
//
// 判定标准是"能不能建立连接并拿到 HTTP 响应"，而不是状态码是否 200：
// 302（未登录）、404 都说明进程活着，正是我们要区分的"网关挂了 vs 上游挂了"。
func (c *Client) Probe(ctx context.Context) ProbeResult {
	start := time.Now()
	resp, err := c.raw(ctx, Request{Method: http.MethodGet, Path: "/music"})
	lat := time.Since(start)
	if err != nil {
		return ProbeResult{Reachable: false, Latency: lat, Err: err}
	}
	defer discard(resp)
	return ProbeResult{Reachable: true, StatusCode: resp.StatusCode, Latency: lat}
}

// classify 把网络层错误翻译成网关错误码。
func classify(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		// 客户端断开或服务关闭，没必要回错误体。
		return httpx.ErrClientGone.Wrap(err)
	case errors.Is(err, context.DeadlineExceeded):
		return httpx.ErrUpstreamTimeout.Wrap(err)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return httpx.ErrUpstreamTimeout.Wrap(err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return httpx.ErrUpstreamTimeout.Wrap(err)
	}
	return httpx.ErrUpstreamUnreachable.Wrap(err)
}

// cleanPath 保证路径以 / 开头并消除 .. 之类的遍历。
func cleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

// discard 读完并关闭响应体。
// 不读完会占着连接不放，高并发下连接池会被耗干。
func discard(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// withCancel 把取消函数绑到响应体上：
// Do 返回后若立刻 cancel，调用方读 body 时会收到 context canceled。
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func withCancel(resp *http.Response, cancel context.CancelFunc) *http.Response {
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp
}
