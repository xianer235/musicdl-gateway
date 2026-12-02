package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// maxJSONBody 是网关愿意读入内存的上游 JSON 上限。
//
// 本地库全量约 700KB，留 8MB 是为了将来搜索/榜单的余量。
// 设上限的意义：上游异常时不会把 1 核 957MB 的机器打爆。
const maxJSONBody = 8 << 20

// GetJSON 发起 GET 并把上游 JSON 解到 v。
//
// 把「发请求 + 查状态码 + 读 body + 解析 + 关闭」收在一处：
// handler 里每多写一次这套流程，就多一处忘记 close 或忘记查状态码的机会。
func (c *Client) GetJSON(ctx context.Context, p string, q url.Values, v any) error {
	resp, err := c.Get(ctx, p, q)
	if err != nil {
		return err
	}
	defer discard(resp)
	return decodeBody(resp, v)
}

// decodeBody 读并解析上游响应体。
func decodeBody(resp *http.Response, v any) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBody+1))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return httpx.ErrClientGone.Wrap(err)
		}
		return httpx.ErrUpstreamUnreachable.Wrap(err)
	}
	if len(body) > maxJSONBody {
		return httpx.ErrUpstreamParseFailed.Wrap(fmt.Errorf("上游响应超过 %d 字节", maxJSONBody))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return statusError(resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, v); err != nil {
		// 上游改版或返回了 HTML 登录页时走到这里。
		// 明确报"解析失败"，而不是返回空结果假装成功。
		return httpx.ErrUpstreamParseFailed.Wrap(err)
	}
	return nil
}

// statusError 把上游非 2xx 翻译成网关错误码。
func statusError(code int, body []byte) error {
	snippet := string(body)
	if len(snippet) > 200 {
		snippet = snippet[:200]
	}
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return httpx.ErrUpstreamAuthFailed.Wrap(fmt.Errorf("上游返回 %d", code))
	case code == http.StatusNotFound:
		return httpx.ErrNotFound.Wrap(fmt.Errorf("上游返回 404: %s", snippet))
	case code >= 500:
		return httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("上游返回 %d: %s", code, snippet))
	default:
		return httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("上游返回 %d: %s", code, snippet))
	}
}
