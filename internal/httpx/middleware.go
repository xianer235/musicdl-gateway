package httpx

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

// Middleware 标准中间件签名。
type Middleware func(http.Handler) http.Handler

// Chain 按声明顺序包裹：Chain(h, a, b) 的执行顺序是 a → b → h。
func Chain(h http.Handler, mw ...Middleware) http.Handler {
	for i := len(mw) - 1; i >= 0; i-- {
		h = mw[i](h)
	}
	return h
}

const HeaderRequestID = "X-Request-Id"

type ctxKeyRequestID struct{}

// RequestID 为每个请求分配一个 ID，写进响应头与请求上下文。
// 客户端自带合法 ID 时沿用，便于 App 侧日志与网关日志对齐。
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(HeaderRequestID)
		if !validRequestID(id) {
			id = newRequestID()
		}
		w.Header().Set(HeaderRequestID, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyRequestID{}, id)))
	})
}

// validRequestID 防止外部塞入超长或含控制字符的 ID 污染日志。
func validRequestID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 随机数不可用时退化为时间戳，仅影响可读性，不影响正确性。
		return "t" + time.Now().Format("20060102150405.000000")
	}
	return hex.EncodeToString(b[:])
}

// GetRequestID 供 handler / 上游客户端取当前请求 ID（没有则返回空串）。
func GetRequestID(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyRequestID{}).(string); ok {
		return v
	}
	return ""
}

// Recover 兜住 panic，返回 500 而不是直接断连接。
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				// 标准库约定：这是主动中止，不该被兜住。
				panic(v)
			}
			slog.Error("handler panic",
				"requestId", GetRequestID(r.Context()),
				"path", r.URL.Path,
				"panic", v,
			)
			WriteError(w, r, ErrInternal)
		}()
		next.ServeHTTP(w, r)
	})
}

// recorder 记录状态码与响应字节数，只用于访问日志。
//
// 实现 Unwrap / Flush 是为了将来 B2 流代理：若包装器吞掉 Flusher，
// 音频流会被缓冲住，播放器起播变慢甚至超时。
type recorder struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *recorder) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *recorder) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *recorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// AccessLog 输出一行结构化访问日志。
//
// 脱敏约定：只记录 path 不记录 query（query 里可能带 extra 等长串），
// 永不记录 Authorization 头与 Cookie。
func AccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		slog.LogAttrs(r.Context(), slog.LevelInfo, "http",
			slog.String("requestId", GetRequestID(r.Context())),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Int64("bytes", rec.bytes),
			slog.Int64("durMs", time.Since(start).Milliseconds()),
			slog.String("ip", clientIP(r)),
		)
	})
}

// clientIP 优先取反代写入的 X-Forwarded-For 首段。
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// Bearer 校验 Authorization: Bearer <token>。
//
// 用常量时间比较：token 是长期有效的静态凭证，普通 == 会因提前返回而泄漏前缀长度。
func Bearer(token string) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !HasValidBearer(r, token) {
				WriteError(w, r, ErrUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// HasValidBearer 判断请求头是否带了正确的 Bearer 令牌。
//
// 抽出来给 /api/cover 用：该端点既接受 Bearer，也接受 URL 签名 tk，
// 鉴权必须在 handler 内按顺序判断，不能直接套 Bearer 中间件。
func HasValidBearer(r *http.Request, token string) bool {
	auth := r.Header.Get("Authorization")
	const prefix = "bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	got := []byte(strings.TrimSpace(auth[len(prefix):]))
	return subtle.ConstantTimeCompare(got, []byte(token)) == 1
}
