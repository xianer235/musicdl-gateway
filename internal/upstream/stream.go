package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// streamHopLimit 是手动跟随重定向的次数上限。
// 在线源的 /music/download 会 302 到各家 CDN，正常 1 跳就够；
// 留 3 跳是给"CDN 再次跳转"留余量，同时防止环状跳转打不住。
const streamHopLimit = 3

// OpenStream 发起一次流式请求（音频、封面这类大 body）。
//
// 与 Do 的区别，每一条都是踩过的坑：
//   - 不套默认超时：一首歌 11MB 传几十秒，10 秒超时必然把流切断；
//     生命周期交给调用方的 ctx（客户端断开时自然取消）。
//   - 不压缩：gzip 破坏 Content-Length 和 Range 语义。
//   - 自己跟随重定向：Do 用的 http.Client 关闭了自动跟随（为了识别登录墙），
//     这里手动跟，并且只把最终结果交给客户端，客户端看到的行为才可预测。
//   - 不做并发去重：每个流是独立请求，不该共享。
//
// 调用方必须关闭返回的 resp.Body。
func (c *Client) OpenStream(ctx context.Context, r Request) (*http.Response, error) {
	if r.Header == nil {
		r.Header = http.Header{}
	}
	r.Header.Set("Accept-Encoding", "identity")

	resp, err := c.raw(ctx, r)
	if err != nil {
		return nil, err
	}

	// 流请求同样可能撞上登录失效（Cookie 过期后上游会跳登录页）。
	// 这里重登后只重试一次，避免无限循环。
	if c.isAuthFailure(resp) {
		discard(resp)
		if err := c.session.Refresh(ctx, c.session.Epoch()); err != nil {
			return nil, err
		}
		if resp, err = c.raw(ctx, r); err != nil {
			return nil, err
		}
		if c.isAuthFailure(resp) {
			discard(resp)
			return nil, httpx.ErrUpstreamAuthFailed.Wrap(errors.New("流请求重登后仍被拒绝"))
		}
	}

	for hop := 0; hop < streamHopLimit; hop++ {
		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			return resp, nil
		}
		loc := resp.Header.Get("Location")
		if loc == "" {
			// 3xx 但没有 Location，属于上游异常，原样交给调用方判断。
			return resp, nil
		}
		// Location 可能是相对路径，也可能是 CDN 的绝对地址，Parse 两种都处理。
		target, err := c.base.Parse(loc)
		if err != nil {
			discard(resp)
			return nil, httpx.ErrUpstreamUnreachable.Wrap(err)
		}
		discard(resp)
		resp, err = c.getAbsolute(ctx, target.String(), r.Header)
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// getAbsolute 直接请求一个绝对 URL（重定向目标，可能已不在上游域内）。
//
// 不走 raw：raw 只接受相对 Path，会强制拼上 base。跳转到 CDN 后域名不同。
func (c *Client) getAbsolute(ctx context.Context, rawURL string, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, httpx.ErrInternal.Wrap(err)
	}
	req.Header = header.Clone()
	if rid := httpx.GetRequestID(ctx); rid != "" {
		req.Header.Set(httpx.HeaderRequestID, rid)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, classify(ctx, err)
	}
	return resp, nil
}

// CopyStream 把上游响应体原样写到 w，直到结束或客户端断开。
//
// 单独抽出来是为了统一两件事：
//   - 缓冲区用 32KB，避免 io.Copy 默认 32KB 之下的多次小 syscall；
//   - 客户端断开（写失败）时不当作网关错误上报，静默结束。
func CopyStream(w io.Writer, body io.Reader) error {
	buf := make([]byte, 32<<10)
	_, err := io.CopyBuffer(w, body, buf)
	return err
}
