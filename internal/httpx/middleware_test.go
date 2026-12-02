package httpx

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	// 测试期间不要往终端刷结构化日志
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.Run()
}

func TestBearerAuth(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	h := Chain(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
		RequestID,
		Bearer(token),
	)

	cases := []struct {
		name     string
		auth     string
		wantCode int
	}{
		{"没有令牌", "", http.StatusUnauthorized},
		{"令牌错误", "Bearer wrong-token-value", http.StatusUnauthorized},
		{"缺少 Bearer 前缀", token, http.StatusUnauthorized},
		{"令牌正确", "Bearer " + token, http.StatusOK},
		{"前缀大小写不敏感", "bearer " + token, http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("状态码 = %d，期望 %d", rec.Code, tc.wantCode)
			}
			if tc.wantCode == http.StatusOK {
				return
			}

			var body errorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("响应不是合法 JSON: %v", err)
			}
			if body.Error.Code != CodeUnauthorized {
				t.Errorf("code = %q，期望 %q", body.Error.Code, CodeUnauthorized)
			}
			if body.Error.Message == "" {
				t.Error("message 不应为空")
			}
			// 401 的响应必须带 requestId，方便用户报障时对日志
			if body.Error.RequestID == "" {
				t.Error("requestId 不应为空")
			}
		})
	}
}

func TestRequestIDPassthrough(t *testing.T) {
	h := Chain(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(GetRequestID(r.Context())))
		}),
		RequestID,
	)

	// 合法 ID 沿用
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(HeaderRequestID, "app-abc123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Body.String(); got != "app-abc123" {
		t.Errorf("requestId = %q", got)
	}

	// 非法 ID（含控制字符）应被丢弃并重新生成
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(HeaderRequestID, "bad id with spaces")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	got := rec.Body.String()
	if got == "" || got == "bad id with spaces" {
		t.Errorf("非法 requestId 未被替换: %q", got)
	}
}

func TestWriteErrorDoesNotLeakCause(t *testing.T) {
	// 内部原因里塞一个敏感串，响应体里不能出现
	secret := "http://music-dl:8080/internal"
	err := ErrUpstreamUnreachable.Wrap(io.ErrUnexpectedEOF)

	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	rec := httptest.NewRecorder()
	WriteError(rec, req, err)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, secret) {
		t.Errorf("响应体泄漏了内部地址: %s", body)
	}
	if strings.Contains(body, "unexpected EOF") {
		t.Errorf("响应体泄漏了内部错误细节: %s", body)
	}
}

func TestWriteErrorUnknownTypeBecomesInternal(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	rec := httptest.NewRecorder()
	WriteError(rec, req, io.EOF)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("未分类错误应返回 500，实际 %d", rec.Code)
	}
	var body errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != CodeInternal {
		t.Errorf("code = %q", body.Error.Code)
	}
}

func TestRecover(t *testing.T) {
	h := Chain(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("boom")
		}),
		RequestID,
		Recover,
	)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic 应转成 500，实际 %d", rec.Code)
	}
}
