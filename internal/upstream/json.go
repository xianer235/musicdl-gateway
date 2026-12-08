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

// PostJSON 发起 POST（JSON body）并把上游 JSON 解到 v。
//
// music-dl 的写接口要求 X-Requested-With: XMLHttpRequest，
// 且如果带 Origin 头则 host 必须与上游一致。网关是反向代理，
// 绝不能把浏览器的 Origin 透传过去，所以这里只设置 X-Requested-With，
// 上游检查 Sec-Fetch-Site 为空即放行（见 music-dl write_guard.go）。
func (c *Client) PostJSON(ctx context.Context, p string, body []byte, v any) error {
	return c.writeJSON(ctx, http.MethodPost, p, body, v)
}

// PutJSON 与 PostJSON 同样带写校验头，用于 music-dl 的改名类接口。
func (c *Client) PutJSON(ctx context.Context, p string, body []byte, v any) error {
	return c.writeJSON(ctx, http.MethodPut, p, body, v)
}

// DeleteJSON 发起 DELETE 并把上游 JSON 解到 v（队列删除等写操作）。
func (c *Client) DeleteJSON(ctx context.Context, p string, q url.Values, v any) error {
	header := http.Header{}
	header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := c.Do(ctx, Request{
		Method: http.MethodDelete,
		Path:   p,
		Query:  q,
		Header: header,
	})
	if err != nil {
		return err
	}
	defer discard(resp)
	return decodeBody(resp, v)
}

// DeleteJSONBody 用于「批量删歌」这类把 id 放在 body 里的 DELETE 接口。
// 上游 collection 的删歌接口同时支持 query 与 JSON body，批量只能走 body。
func (c *Client) DeleteJSONBody(ctx context.Context, p string, body []byte, v any) error {
	return c.writeJSON(ctx, http.MethodDelete, p, body, v)
}

func (c *Client) writeJSON(ctx context.Context, method, p string, body []byte, v any) error {
	header := http.Header{}
	header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := c.Do(ctx, Request{
		Method: method,
		Path:   p,
		Body:   body,
		Header: header,
	})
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
	case code == http.StatusBadRequest:
		// 400 是「请求本身有问题」，不是连不上。混在 502 里会让 App 显示
		// 「检查 NAS 是否在运行」，把人往错误方向带（删歌撞到已不存在的文件就是这种）。
		return httpx.ErrInvalidRequest.Wrap(fmt.Errorf("上游返回 400: %s", snippet))
	case code >= 500:
		return httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("上游返回 %d: %s", code, snippet))
	default:
		return httpx.ErrUpstreamUnreachable.Wrap(fmt.Errorf("上游返回 %d: %s", code, snippet))
	}
}
