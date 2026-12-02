package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
)

// WriteJSON 先序列化到内存再写出。
//
// 原因：如果直接给 ResponseWriter 编码，中途出错会已经发出 200 头，
// 客户端拿到半个 JSON，比返回 500 更难排查。
func WriteJSON(w http.ResponseWriter, status int, v any) {
	buf := &bytes.Buffer{}
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// 序列化失败只可能是代码问题（比如含 chan 字段），此时已无法优雅降级。
		slog.Error("响应序列化失败", "err", err)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"网关内部错误"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// errorEnvelope 与 02 文档约定的结构保持一致：
//
//	{"error":{"code":"...","message":"...","hint":"...","requestId":"..."}}
type errorEnvelope struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Hint      string `json:"hint,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

// WriteError 把任意错误写成统一错误体。
// 非 *Error 类型一律降级为 500，避免把 Go 内部错误（可能含上游地址）泄漏出去。
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrClientGone) {
		// 连接已断，写不了也没必要写。
		return
	}

	e, ok := As(err)
	if !ok {
		slog.Error("未分类的内部错误",
			"requestId", GetRequestID(r.Context()),
			"err", err,
		)
		e = ErrInternal
	}

	// 5xx 用 Error 级别，4xx 是预期内的用户/上游问题，用 Warn。
	level := slog.LevelWarn
	if e.Status >= 500 {
		level = slog.LevelError
	}
	attrs := []slog.Attr{
		slog.String("requestId", GetRequestID(r.Context())),
		slog.String("code", e.Code),
		slog.Int("status", e.Status),
	}
	if e.Cause != nil {
		attrs = append(attrs, slog.String("cause", e.Cause.Error()))
	}
	slog.LogAttrs(r.Context(), level, "请求失败", attrs...)

	WriteJSON(w, e.Status, errorEnvelope{Error: errorDetail{
		Code:      e.Code,
		Message:   e.Message,
		Hint:      e.Hint,
		RequestID: GetRequestID(r.Context()),
	}})
}
