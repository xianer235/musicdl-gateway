package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/config"
	"github.com/xianer235/musicdl-gateway/internal/httpx"
	"github.com/xianer235/musicdl-gateway/internal/sign"
	"github.com/xianer235/musicdl-gateway/internal/upstream"
)

// coverUpstream 返回一张假图片，用来验证鉴权通过后能走到代理逻辑。
func coverUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/music/login":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok", Path: "/music"})
			http.Redirect(w, r, "/music", http.StatusFound)
		case "/music/cover_proxy", "/music/local_music/cover":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("fake-image"))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newCoverHandler(t *testing.T) (*coverHandler, *sign.CoverSigner) {
	t.Helper()
	base, err := url.Parse(coverUpstream(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Token:           testToken,
		BaseURL:         base,
		UpstreamTimeout: 3 * time.Second,
	}
	return &coverHandler{
		client: upstream.NewClient(cfg),
		token:  cfg.Token,
		signer: sign.NewCoverSigner(cfg.Token),
	}, sign.NewCoverSigner(cfg.Token)
}

func coverRequestPath(values url.Values) string {
	return "/api/cover?" + values.Encode()
}

func TestCoverAcceptsBearer(t *testing.T) {
	h, _ := newCoverHandler(t)
	values := url.Values{}
	values.Set("url", "https://img.example.com/a.jpg")

	for _, token := range []string{testToken, ""} {
		req := httptest.NewRequest(http.MethodGet, coverRequestPath(values), nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if token == "" {
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("无凭证 = %d，期望 401", rec.Code)
			}
			continue
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("Bearer = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
			t.Errorf("Content-Type = %q", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=604800" {
			t.Errorf("Cache-Control = %q（封面应长期缓存）", cc)
		}
	}
}

func TestCoverAcceptsSignedURL(t *testing.T) {
	h, signer := newCoverHandler(t)
	raw := "https://img.example.com/a.jpg?x=1&y=2"

	values := url.Values{}
	values.Set("url", raw)
	values.Set("tk", signer.SignValue(sign.CoverLabelURL, raw))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, coverRequestPath(values), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("tk 鉴权 = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestCoverAcceptsSignedID(t *testing.T) {
	h, signer := newCoverHandler(t)
	values := url.Values{}
	values.Set("id", "local-42")
	values.Set("tk", signer.SignValue(sign.CoverLabelID, "local-42"))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, coverRequestPath(values), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("id 形态 tk = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestCoverRejectsBadSignature(t *testing.T) {
	h, signer := newCoverHandler(t)
	raw := "https://img.example.com/a.jpg"
	other := "https://img.example.com/b.jpg"

	cases := []struct {
		name   string
		values url.Values
	}{
		{
			name: "篡改 tk",
			values: url.Values{
				"url": {raw},
				"tk":  {signer.SignValue(sign.CoverLabelURL, raw) + "A"},
			},
		},
		{
			name: "tk 绑定的是另一个 url",
			values: url.Values{
				"url": {raw},
				"tk":  {signer.SignValue(sign.CoverLabelURL, other)},
			},
		},
		{
			name: "id 签名冒充 url 签名",
			values: url.Values{
				"url": {raw},
				"tk":  {signer.SignValue(sign.CoverLabelID, raw)},
			},
		},
		{
			name:   "只有 tk 没有 url/id",
			values: url.Values{"tk": {signer.SignValue(sign.CoverLabelURL, raw)}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, coverRequestPath(c.values), nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("状态码 = %d，期望 401（body=%s）", rec.Code, rec.Body.String())
			}
			var body struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Error.Code != httpx.CodeUnauthorized {
				t.Errorf("code = %q", body.Error.Code)
			}
		})
	}
}
