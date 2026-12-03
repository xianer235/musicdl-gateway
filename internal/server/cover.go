package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/sign"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

var errMissingCoverURL = errors.New("缺少封面地址")

// coverCacheSeconds 是一周的浏览器/CDN 缓存。
//
// 封面图内容基本不变，重复验证没有意义；同时封面体积小，
// 让 App 缓存住能明显减少列表滚动时的请求数。
const coverCacheSeconds = 604800

// coverHandler 实现 D3：GET /api/cover?url=<encoded>[&name=&artist=]
//
// 转发给上游 /music/cover_proxy。网关自己再挡一道，不是因为不信任上游，
// 而是这个端点将来可能被扩充为"按 source+id 取封面"，
// 一旦路由改成直接抓远程图片，内网地址检查就是最后一道闸。
type coverHandler struct {
	client *upstream.Client
	token  string
	signer *sign.CoverSigner
}

func (h *coverHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 鉴权必须在 handler 内做，不能套 Bearer 中间件：
	// 播放页/锁屏的封面由 AVPlayer 之类系统组件加载，带不了 Authorization 头，
	// 只能靠 URL 里的 tk 签名证明身份；App 直接调接口时仍用 Bearer。
	if !h.authorized(r) {
		httpx.WriteError(w, r, httpx.ErrUnauthorized)
		return
	}

	q := r.URL.Query()
	// 本地曲目封面：上游 /music/local_music/cover?id=... 会从内嵌标签或
	// 同名图片文件取图。这条路径没有 url 参数，不走 SSRF 检查。
	if id := strings.TrimSpace(q.Get("id")); id != "" {
		values := url.Values{}
		values.Set("id", id)
		h.serve(r, w, "/music/local_music/cover", values)
		return
	}

	raw := strings.TrimSpace(q.Get("url"))
	if raw == "" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(errMissingCoverURL))
		return
	}

	u, err := url.Parse(raw)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("封面地址必须是 http/https，收到 %q", u.Scheme)))
		return
	}
	if isPrivateHost(u.Hostname()) {
		// 防止被当成内网探测工具：/api/cover?url=http://192.168.1.1/ 之类。
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(fmt.Errorf("不允许代理内网地址 %q", u.Hostname())))
		return
	}

	values := url.Values{}
	values.Set("url", raw)
	if n := q.Get("name"); n != "" {
		values.Set("name", n)
	}
	if a := q.Get("artist"); a != "" {
		values.Set("artist", a)
	}
	h.serve(r, w, "/music/cover_proxy", values)
}

// authorized：有效 tk 放行，否则回落到 Bearer。
//
// tk 与被签名的值绑定，拿到一个封面的 tk 无法换 url 或换 id 复用。
// 签名用 Query().Get 的原始值，和 App 端计算时的字符串保持一致。
func (h *coverHandler) authorized(r *http.Request) bool {
	q := r.URL.Query()
	if tk := q.Get("tk"); tk != "" {
		if rawURL := q.Get("url"); rawURL != "" && h.signer.VerifyValue(sign.CoverLabelURL, rawURL, tk) {
			return true
		}
		if rawID := q.Get("id"); rawID != "" && h.signer.VerifyValue(sign.CoverLabelID, rawID, tk) {
			return true
		}
	}
	return httpx.HasValidBearer(r, h.token)
}

func (h *coverHandler) serve(r *http.Request, w http.ResponseWriter, path string, q url.Values) {
	resp, err := h.client.Get(r.Context(), path, q)
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// 上游取不到图（404/502）时如实回 502：封面缺失不该被 App 当成"没这首歌"。
		httpx.WriteError(w, r, httpx.ErrUpstreamUnreachable.Wrap(
			fmt.Errorf("取封面失败，上游返回 %d", resp.StatusCode)))
		return
	}

	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "image/") {
		httpx.WriteError(w, r, httpx.ErrUpstreamParseFailed.Wrap(
			fmt.Errorf("上游返回的不是图片: %q", ct)))
		return
	}

	w.Header().Set("Content-Type", ct)
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", coverCacheSeconds))

	w.WriteHeader(http.StatusOK)
	if err := upstream.CopyStream(w, resp.Body); err != nil && !isClientGone(err) {
		httpx.WriteError(w, r, httpx.ErrInternal.Wrap(err))
	}
}

// isPrivateHost 判断主机名是否指向本机/内网/链路本地。
//
// 同时处理 IP 字面量和 "localhost" 这类名字：
// 主机名无法在这里做 DNS 解析（会引入阻塞和不稳定），
// 但没有域名的内网服务通常就用这类固定名字，所以按后缀拦。
func isPrivateHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" {
		return true
	}
	switch h {
	case "localhost", "localhost.localdomain", "ip6-localhost", "ip6-loopback":
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa"} {
		if strings.HasSuffix(h, suffix) {
			return true
		}
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}
