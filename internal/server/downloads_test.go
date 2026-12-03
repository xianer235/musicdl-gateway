package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestOriginalCoverURL(t *testing.T) {
	raw := "https://p1.music.126.net/cover.jpg?param=300y300"
	escaped := url.QueryEscape(raw)

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"相对代理地址还原", "/api/cover?url=" + escaped, raw},
		{"绝对代理地址还原", "https://mapi.example.com/api/cover?url=" + escaped, raw},
		{"裸地址原样返回", raw, raw},
		{"空值返回空", "", ""},
		{"本地 id 形态不动", "/api/cover?id=abc", "/api/cover?id=abc"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := originalCoverURL(c.in); got != c.want {
				t.Fatalf("originalCoverURL(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// fakeDownloadClient 记录提交给上游的请求体，用来断言 cover 已被还原。
type fakeDownloadClient struct {
	posted []byte
}

func (f *fakeDownloadClient) GetJSON(_ context.Context, _ string, _ url.Values, v any) error {
	return json.Unmarshal([]byte(`{"tasks":[],"total":0,"counts":{},"page":1,"total_pages":1}`), v)
}

func (f *fakeDownloadClient) PostJSON(_ context.Context, _ string, body []byte, v any) error {
	f.posted = append([]byte(nil), body...)
	return json.Unmarshal([]byte(`{"added":1,"existing":0}`), v)
}

func (f *fakeDownloadClient) DeleteJSON(_ context.Context, _ string, _ url.Values, v any) error {
	return json.Unmarshal([]byte(`{}`), v)
}

func TestEnqueueUnwrapsGatewayCover(t *testing.T) {
	raw := "https://p1.music.126.net/cover.jpg?param=300y300"
	body := `{"songs":[{
		"id":"123","source":"netease","title":"歌名","artist":"歌手","album":"专辑",
		"cover":"/api/cover?url=` + url.QueryEscape(raw) + `",
		"extra":"{}"
	}]}`

	client := &fakeDownloadClient{}
	h := &downloadsHandler{client: client}

	req := httptest.NewRequest(http.MethodPost, "/api/downloads", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.enqueue(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}

	var payload struct {
		Songs []upstreamSong `json:"songs"`
	}
	if err := json.Unmarshal(client.posted, &payload); err != nil {
		t.Fatalf("解析提交体失败: %v", err)
	}
	if len(payload.Songs) != 1 {
		t.Fatalf("提交歌曲数 = %d, want 1", len(payload.Songs))
	}
	if got := payload.Songs[0].Cover; got != raw {
		t.Fatalf("提交给上游的 cover = %q, want %q", got, raw)
	}
	// 上游只认 name。这条断言守住「下载文件名变成 Unknown - 歌手」那个回归。
	if got := payload.Songs[0].Name; got != "歌名" {
		t.Fatalf("提交给上游的 name = %q, want 歌名", got)
	}
	if strings.Contains(string(client.posted), `"title"`) {
		t.Fatalf("提交体不该再带 title 字段: %s", client.posted)
	}
}

// 02 文档的契约字段是 name，App 早期按 title 传过一阵。
// 两种写法都要能入队，否则老版本 App 会静默丢歌名。
func TestEnqueueAcceptsNameField(t *testing.T) {
	body := `{"songs":[{
		"id":"456","source":"qq","name":"七里香","artist":"周杰伦","album":"七里香",
		"cover":"","extra":"{}"
	}]}`

	client := &fakeDownloadClient{}
	h := &downloadsHandler{client: client}

	req := httptest.NewRequest(http.MethodPost, "/api/downloads", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.enqueue(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Songs []upstreamSong `json:"songs"`
	}
	if err := json.Unmarshal(client.posted, &payload); err != nil {
		t.Fatalf("解析提交体失败: %v", err)
	}
	if len(payload.Songs) != 1 || payload.Songs[0].Name != "七里香" {
		t.Fatalf("按 name 提交的曲目没有正确转发: %s", client.posted)
	}
}

// fakeHistoryClient 只实现 history 需要的 GetJSON，并记录透传的分页参数。
type fakeHistoryClient struct {
	query url.Values
	body  string
}

func (f *fakeHistoryClient) GetJSON(_ context.Context, _ string, q url.Values, v any) error {
	f.query = q
	return json.Unmarshal([]byte(f.body), v)
}

func (f *fakeHistoryClient) PostJSON(_ context.Context, _ string, _ []byte, _ any) error {
	return nil
}

func (f *fakeHistoryClient) DeleteJSON(_ context.Context, _ string, _ url.Values, _ any) error {
	return nil
}

func TestDownloadHistoryNormalized(t *testing.T) {
	client := &fakeHistoryClient{body: `{
		"records":[
			{"ID":7,"Name":"稻香","Artist":"周杰伦","Status":"completed","CreatedAt":"2026-12-03T12:00:00.123456789+08:00"},
			{"ID":"8","Name":"晴天","Artist":"周杰伦","Status":"failed","CreatedAt":""}
		],
		"total":42,"page":2
	}`}
	h := &downloadsHandler{client: client}

	req := httptest.NewRequest(http.MethodGet, "/api/downloads/history?page=2&page_size=10", nil)
	rec := httptest.NewRecorder()
	h.history(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if client.query.Get("page") != "2" || client.query.Get("page_size") != "10" {
		t.Errorf("分页参数未透传: %v", client.query)
	}

	var resp struct {
		Tasks []struct {
			ID         string `json:"id"`
			Title      string `json:"title"`
			Artist     string `json:"artist"`
			Status     string `json:"status"`
			FinishedAt string `json:"finishedAt"`
		} `json:"tasks"`
		Total int `json:"total"`
		Page  int `json:"page"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total != 42 || resp.Page != 2 {
		t.Errorf("total/page = %d/%d", resp.Total, resp.Page)
	}
	if len(resp.Tasks) != 2 {
		t.Fatalf("tasks = %d", len(resp.Tasks))
	}
	if resp.Tasks[0].ID != "7" || resp.Tasks[0].Title != "稻香" {
		t.Errorf("首条 = %+v", resp.Tasks[0])
	}
	// 纳秒时间戳归一成秒级 RFC3339，且转成 UTC。
	if want := "2026-12-03T04:00:00Z"; resp.Tasks[0].FinishedAt != want {
		t.Errorf("finishedAt = %q, want %q", resp.Tasks[0].FinishedAt, want)
	}
	if resp.Tasks[1].FinishedAt != "" {
		t.Errorf("空时间应原样返回空串，实际 %q", resp.Tasks[1].FinishedAt)
	}
}
