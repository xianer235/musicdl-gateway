package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// staticGetClient 实现 htmlClient，返回固定的 HTML。
// 只用于验证 handler 的解析与响应形状，不碰真实上游。
type staticGetClient struct {
	body string
	path string
	q    url.Values
}

func (c *staticGetClient) Get(_ context.Context, p string, q url.Values) (*http.Response, error) {
	c.path = p
	c.q = q
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(c.body)),
	}, nil
}

func fixtureClient(t *testing.T, name string) *staticGetClient {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "parse", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return &staticGetClient{body: string(data)}
}

func TestSearchEndpoint(t *testing.T) {
	client := fixtureClient(t, "search-zhoujielun.html")
	h := &exploreHandler{client: client}

	r := httptest.NewRequest("GET", "/api/search?q=%E5%91%A8%E6%9D%B0%E4%BC%A6&type=song", nil)
	w := httptest.NewRecorder()
	h.search(w, r)

	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if client.path != "/music/search" {
		t.Errorf("上游路径错误: %q", client.path)
	}
	var resp struct {
		Songs []struct {
			ID     string         `json:"id"`
			Source string         `json:"source"`
			Title  string         `json:"title"`
			Extra  map[string]any `json:"extra"`
		} `json:"songs"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Songs) < 20 {
		t.Errorf("期望 ≥20 首，实际 %d", len(resp.Songs))
	}
	if resp.Total < 69 {
		t.Errorf("期望 total≥69，实际 %d", resp.Total)
	}
	if resp.Songs[0].ID == "" || resp.Songs[0].Title == "" || resp.Songs[0].Extra == nil {
		t.Errorf("字段不完整: %+v", resp.Songs[0])
	}
}

func TestSearchMissingQuery(t *testing.T) {
	h := &exploreHandler{}
	r := httptest.NewRequest("GET", "/api/search", nil)
	w := httptest.NewRecorder()
	h.search(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("want 400, got %d", w.Code)
	}
}

func TestCoverURL(t *testing.T) {
	h := &exploreHandler{}
	if got := h.coverURL(""); got != "" {
		t.Errorf("空封面应返回空串: %q", got)
	}
	got := h.coverURL("https://img.example.com/a.jpg?x=1&y=2")
	want := "/api/cover?url=" + url.QueryEscape("https://img.example.com/a.jpg?x=1&y=2")
	if got != want {
		t.Errorf("coverURL=%q want=%q", got, want)
	}
}

func TestParseSources(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/search?sources=netease&sources=qq,kugou&sources=netease", nil)
	got := parseSources(r)
	want := []string{"netease", "qq", "kugou"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v want %v", got, want)
		}
	}
}

// 「全部」分类点开时 categoryId 为空，网关必须放行并原样透传，
// 让 music-dl 上游用自己的兜底（否则 App 点「全部」直接 400）。
func TestCategoryPlaylistsEmptyIDPassesThrough(t *testing.T) {
	client := &staticGetClient{body: `<div class="playlist-grid-container"></div>`}
	h := &exploreHandler{client: client}
	r := httptest.NewRequest(
		"GET",
		"/api/category-playlists?source=netease&categoryId=&categoryName=%E5%85%A8%E9%83%A8",
		nil,
	)
	w := httptest.NewRecorder()
	h.categoryPlaylists(w, r)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if client.path != "/music/category_playlists" {
		t.Errorf("上游路径错误: %q", client.path)
	}
	if got := client.q.Get("source"); got != "netease" {
		t.Errorf("source=%q", got)
	}
	if _, ok := client.q["category_id"]; ok {
		t.Errorf("空 ID 不应写 category_id，实际 %q", client.q.Get("category_id"))
	}
	if got := client.q.Get("category_name"); got != "全部" {
		t.Errorf("category_name=%q，期望「全部」", got)
	}
}

// 缺少 source 仍应拒绝。
func TestCategoryPlaylistsRequiresSource(t *testing.T) {
	h := &exploreHandler{client: &staticGetClient{body: ""}}
	r := httptest.NewRequest("GET", "/api/category-playlists?categoryId=5", nil)
	w := httptest.NewRecorder()
	h.categoryPlaylists(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("want 400, got %d", w.Code)
	}
}
