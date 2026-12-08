package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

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

	// library + matcher 用于「文件里没有封面」时的在线匹配。
	// 两者都可为 nil（单测或未启用时），此时行为退回纯透传。
	library *Library
	matcher *matcher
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
		h.serveLocalCover(w, r, id)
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
	if !h.serveImage(w, r, "/music/cover_proxy", values) {
		httpx.WriteError(w, r, httpx.ErrUpstreamUnreachable.Wrap(
			fmt.Errorf("取封面失败，上游没有返回图片")))
	}
}

// serveLocalCover 按曲目 id 取封面，两级来源：
//
//  1. 文件本身：内嵌标签或同目录同名图片（上游 /music/local_music/cover）；
//  2. 真没有时按「歌名 + 歌手」在线匹配一张。
//
// 第二级只在这一首被播放/展示时触发，不做整库批量匹配。
func (h *coverHandler) serveLocalCover(w http.ResponseWriter, r *http.Request, id string) {
	values := url.Values{}
	values.Set("id", id)
	if h.serveImage(w, r, "/music/local_music/cover", values) {
		return
	}

	title, artist := h.trackLabels(r.Context(), id)
	if h.matcher != nil && title != "" {
		if found := h.matcher.find(r.Context(), title, artist); found != nil && found.Cover != "" {
			values = url.Values{}
			values.Set("url", found.Cover)
			values.Set("name", title)
			values.Set("artist", artist)
			if h.serveImage(w, r, "/music/cover_proxy", values) {
				return
			}
		}
	}

	// 封面缺失不该被 App 当成"没这首歌"，但也不能 200 空图。
	httpx.WriteError(w, r, httpx.ErrUpstreamUnreachable.Wrap(
		fmt.Errorf("本地曲目 %s 没有内嵌封面，也没匹配到在线封面", id)))
}

// trackLabels 从整库缓存反查歌名与歌手，用于在线匹配。
// 查不到就返回空串，调用方跳过匹配（不影响「没有封面」这个结论）。
func (h *coverHandler) trackLabels(ctx context.Context, id string) (title, artist string) {
	if h.library == nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	track, ok, err := h.library.ByID(ctx, id)
	if err != nil {
		slog.Warn("在线匹配：反查曲目失败", "id", id, "err", err)
		return "", ""
	}
	if !ok {
		return "", ""
	}
	return track.Name, track.Artist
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

// serveImage 把上游图片写进响应，成功返回 true。
//
// 失败**不写错误体**：调用方还要接着试下一个来源（内嵌 → 在线匹配），
// 所以这里只回报结果，由调用方在全部失败后统一写错误。
func (h *coverHandler) serveImage(w http.ResponseWriter, r *http.Request, path string, q url.Values) bool {
	resp, err := h.client.Get(r.Context(), path, q)
	if err != nil {
		slog.Warn("取封面失败：请求上游出错", "path", path, "err", err)
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		slog.Info("取封面失败：上游非 200", "path", path, "status", resp.StatusCode)
		return false
	}

	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "image/") {
		slog.Warn("取封面失败：上游返回的不是图片", "path", path, "contentType", ct)
		return false
	}

	w.Header().Set("Content-Type", ct)
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", coverCacheSeconds))

	w.WriteHeader(http.StatusOK)
	if err := upstream.CopyStream(w, resp.Body); err != nil && !isClientGone(err) {
		// 响应头已经发出去了，这里只能记日志，不能再写错误体。
		slog.Warn("封面传输中断", "path", path, "err", err)
	}
	return true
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
