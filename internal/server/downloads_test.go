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
		Songs []downloadSong `json:"songs"`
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
}
