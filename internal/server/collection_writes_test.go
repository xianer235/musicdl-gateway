package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// fakeCollectionWriteClient 只记录转发的请求，代替真的 music-dl。
type fakeCollectionWriteClient struct {
	calls []string
}

func (f *fakeCollectionWriteClient) record(method, path string, body []byte) {
	f.calls = append(f.calls, method+" "+path+" "+string(body))
}

func (f *fakeCollectionWriteClient) PostJSON(_ context.Context, p string, body []byte, v any) error {
	f.record(http.MethodPost, p, body)
	if strings.HasSuffix(p, "/songs/batch") {
		return json.Unmarshal([]byte(`{"requested":2,"added":1,"duplicate":1,"failed":0}`), v)
	}
	return json.Unmarshal([]byte(`{"id":7,"name":"我喜欢的歌"}`), v)
}

func (f *fakeCollectionWriteClient) PutJSON(_ context.Context, p string, body []byte, v any) error {
	f.record(http.MethodPut, p, body)
	return json.Unmarshal([]byte(`{"status":"ok"}`), v)
}

func (f *fakeCollectionWriteClient) DeleteJSON(_ context.Context, p string, _ url.Values, v any) error {
	f.record(http.MethodDelete, p, nil)
	return json.Unmarshal([]byte(`{"status":"ok"}`), v)
}

func (f *fakeCollectionWriteClient) DeleteJSONBody(_ context.Context, p string, body []byte, v any) error {
	f.record(http.MethodDelete, p, body)
	return json.Unmarshal([]byte(`{"status":"ok"}`), v)
}

func newCollectionWriteServer(f *fakeCollectionWriteClient) http.Handler {
	h := &collectionWriteHandler{client: f}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/library/collections", h.create)
	mux.HandleFunc("PUT /api/library/collections/{id}", h.rename)
	mux.HandleFunc("DELETE /api/library/collections/{id}", h.delete)
	mux.HandleFunc("POST /api/library/collections/{id}/songs", h.addSongs)
	mux.HandleFunc("DELETE /api/library/collections/{id}/songs", h.removeSongs)
	return mux
}

func TestCollectionCreateAndAddSongs(t *testing.T) {
	fake := &fakeCollectionWriteClient{}
	mux := newCollectionWriteServer(fake)

	created := doJSON(t, mux, http.MethodPost, "/api/library/collections",
		`{"name":"  我喜欢的歌  ","description":"来自手机"}`)
	if created.Code != http.StatusOK {
		t.Fatalf("建歌单状态码 = %d，响应 %s", created.Code, created.Body.String())
	}
	var got struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析建歌单响应失败: %v", err)
	}
	if got.ID != "7" || got.Name != "我喜欢的歌" {
		t.Fatalf("建歌单返回不对: %+v", got)
	}
	if len(fake.calls) != 1 || !strings.Contains(fake.calls[0], "name\":\"我喜欢的歌\"") {
		t.Fatalf("上游请求不对: %v", fake.calls)
	}

	added := doJSON(t, mux, http.MethodPost, "/api/library/collections/7/songs",
		`{"songs":[{"id":"a","source":"netease","name":"A"},{"id":"b","source":"qq","name":"B"}]}`)
	if added.Code != http.StatusOK {
		t.Fatalf("批量加歌状态码 = %d，响应 %s", added.Code, added.Body.String())
	}
	if !strings.Contains(added.Body.String(), `"added":1`) {
		t.Fatalf("没有转发上游的加歌统计: %s", added.Body.String())
	}
	last := fake.calls[len(fake.calls)-1]
	if !strings.HasPrefix(last, "POST /music/collections/7/songs/batch") ||
		!strings.Contains(last, `"source":"qq"`) {
		t.Fatalf("批量加歌转发不对: %s", last)
	}
}

func TestCollectionRemoveSongsCarriesBody(t *testing.T) {
	fake := &fakeCollectionWriteClient{}
	mux := newCollectionWriteServer(fake)

	rec := doJSON(t, mux, http.MethodDelete, "/api/library/collections/7/songs",
		`{"songs":[{"id":"a","source":"netease"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("删歌状态码 = %d，响应 %s", rec.Code, rec.Body.String())
	}
	if len(fake.calls) != 1 ||
		!strings.HasPrefix(fake.calls[0], "DELETE /music/collections/7/songs ") ||
		!strings.Contains(fake.calls[0], `"id":"a"`) {
		t.Fatalf("删歌必须带 JSON body 转发: %v", fake.calls)
	}
}

func TestCollectionWritesRejectBadInput(t *testing.T) {
	fake := &fakeCollectionWriteClient{}
	mux := newCollectionWriteServer(fake)

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/library/collections", `{"name":"  "}`},
		{http.MethodPost, "/api/library/collections/abc/songs", `{"songs":[{"id":"a","source":"netease"}]}`},
		{http.MethodPost, "/api/library/collections/7/songs", `{"songs":[{"id":"a"}]}`},
		{http.MethodDelete, "/api/library/collections/7/songs", `{"songs":[]}`},
	}
	for _, tc := range cases {
		rec := doJSON(t, mux, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s 状态码 = %d，期望 400；响应 %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	if len(fake.calls) != 0 {
		t.Fatalf("校验失败时不能转发上游: %v", fake.calls)
	}
}
