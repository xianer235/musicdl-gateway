package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/sign"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

var (
	errMissingID     = errors.New("缺少歌曲 id")
	errTrackNotFound = errors.New("本地库里没有这首歌（可能已删除或刚加入还没刷新）")
	errTokenExpired  = errors.New("播放地址已过期")
)

// streamClaims 是播放令牌的载荷。
//
// 字段名用单字母缩写：这个 JSON 会进 URL path，1000 首歌的 extra 加起来
// 若用完整字段名会让 URL 长到几百字符，nginx 默认 request line 上限 8KB 虽够用，
// 但短一点对日志和 CDN 都友好。
type streamClaims struct {
	Source string `json:"s"`
	ID     string `json:"i"`
	Name   string `json:"n"`
	Artist string `json:"a"`
	Album  string `json:"al,omitempty"`
	Cover  string `json:"c,omitempty"`
	Extra  string `json:"x,omitempty"`
	Exp    int64  `json:"e"`
}

// streamHandler 实现 B2：GET /api/stream/{token}
//
// 这个端点**不校验 Bearer 令牌**，令牌本身就是 URL 里的签名，理由见 sign 包注释。
// 也正因为如此，令牌不能长期有效、不能包含任何敏感信息，这里两者都满足。
type streamHandler struct {
	client *upstream.Client
	signer *sign.Signer
}

func (h *streamHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if token == "" {
		httpx.WriteError(w, r, httpx.ErrUnauthorized.Wrap(errors.New("缺少播放令牌")))
		return
	}

	var c streamClaims
	if err := h.signer.Verify(token, &c); err != nil {
		httpx.WriteError(w, r, httpx.ErrUnauthorized.Wrap(err))
		return
	}
	if time.Now().Unix() > c.Exp {
		httpx.WriteError(w, r, httpx.ErrUnauthorized.Wrap(errTokenExpired))
		return
	}

	q := url.Values{}
	q.Set("id", c.ID)
	q.Set("source", c.Source)
	q.Set("name", c.Name)
	q.Set("artist", c.Artist)
	q.Set("album", c.Album)
	q.Set("cover", c.Cover)
	if c.Extra != "" {
		q.Set("extra", c.Extra)
	}
	// stream=1 是上游的"边下边播"开关，实测它才会正常处理 Range。
	q.Set("stream", "1")

	// 只透传与断点续传相关的请求头。Range 是拖进度条的关键，
	// If-Range 防止"文件变了还在续传旧内容"。
	header := http.Header{}
	for _, k := range []string{"Range", "If-Range", "If-None-Match"} {
		if v := r.Header.Get(k); v != "" {
			header.Set(k, v)
		}
	}

	resp, err := h.client.OpenStream(r.Context(), upstream.Request{
		Method: http.MethodGet,
		Path:   "/music/download",
		Query:  q,
		Header: header,
	})
	if err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// 416 要让播放器自己看到，才能正确处理"请求的区间超出文件"。
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		if v := resp.Header.Get("Content-Range"); v != "" {
			w.Header().Set("Content-Range", v)
		}
		w.WriteHeader(resp.StatusCode)
		return
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		httpx.WriteError(w, r, httpx.ErrUpstreamUnreachable.Wrap(
			fmt.Errorf("上游取流返回 %d", resp.StatusCode)))
		return
	}

	// 白名单式透传：只带播放语义相关的头，上游的 Set-Cookie、Server 等一律不出网。
	for _, k := range []string{
		"Content-Type", "Content-Length", "Content-Range",
		"Accept-Ranges", "Last-Modified", "ETag",
	} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	// 令牌 10 分钟有效，缓存就别超过它，免得 App 拿着过期地址重放。
	w.Header().Set("Cache-Control", "private, max-age=600")

	w.WriteHeader(resp.StatusCode)
	// 客户端断开（切歌、拖进度条、退到后台）时写会失败，这是播放的常态，
	// 不能当网关故障记 ERROR —— 否则一切歌就刷一片错误日志。
	// 此时响应头已经发出，也写不了错误体，只留一条 debug。
	if err := upstream.CopyStream(w, resp.Body); err != nil && !isClientGone(err) {
		slog.Warn("音频流转发中断",
			"requestId", httpx.GetRequestID(r.Context()),
			"err", err,
		)
	}
}

// isClientGone 判断写响应失败是否只是"客户端不听了"。
func isClientGone(err error) bool {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed):
		return true
	case errors.Is(err, syscall.EPIPE), errors.Is(err, syscall.ECONNRESET):
		return true
	case errors.Is(err, http.ErrHandlerTimeout):
		return true
	}
	return false
}
