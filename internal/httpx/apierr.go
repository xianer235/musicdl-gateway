// Package httpx 负责网关对外 HTTP 层的公共能力：
// 统一 JSON 响应、统一错误体、中间件（requestId / 访问日志 / 令牌校验 / panic 兜底）。
//
// 错误码与 HTTP 状态的对应关系见 02-网关功能清单.md 的 I 节，不要随意新增。
package httpx

import "errors"

// 错误码常量。客户端按 code 分支处理，改字符串等于改接口契约。
const (
	CodeUnauthorized        = "unauthorized"
	CodeInvalidRequest      = "invalid_request"
	CodeNotFound            = "not_found"
	CodeRateLimited         = "rate_limited"
	CodeUpstreamUnreachable = "upstream_unreachable"
	CodeUpstreamTimeout     = "upstream_timeout"
	CodeUpstreamAuthFailed  = "upstream_auth_failed"
	CodeUpstreamParseFailed = "upstream_parse_failed"
	CodeUpstreamUnplayable  = "upstream_unplayable"
	CodeInternal            = "internal"

	// CodeConflict：PUT 备份时 baseRev 与服务器不一致（另一台设备先写了）。
	CodeConflict = "conflict"

	// CodeStorageUnavailable：网关没有可写的数据目录（没挂 /data 卷）。
	CodeStorageUnavailable = "storage_unavailable"
)

// Error 是网关所有失败路径的统一表示。
//
// 字段分两类，边界必须守住（对应 F4 不泄漏上游）：
//   - Status/Code/Message/Hint 会原样写进响应体，Message 与 Hint 必须是给用户看的人话，
//     不得出现上游地址、容器名、Cookie、账号密码；
//   - Cause 只进日志，永远不出网。
type Error struct {
	Status  int
	Code    string
	Message string // 人话，App 可直接展示
	Hint    string // 该怎么办，可为空
	Cause   error  // 仅日志用
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return e.Code + ": " + e.Message + ": " + e.Cause.Error()
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

// Wrap 返回带内部原因的新错误，不修改原对象。
// 预定义错误是包级单例、会被并发共享，直接改 Cause 会造成错误信息串台。
func (e *Error) Wrap(cause error) *Error {
	if cause == nil {
		return e
	}
	clone := *e
	clone.Cause = cause
	return &clone
}

// Status 与 code 的组合由功能清单固定，这里集中定义，避免各处硬编码。
var (
	ErrUnauthorized = &Error{
		Status:  401,
		Code:    CodeUnauthorized,
		Message: "访问令牌不正确",
		Hint:    "在 App 设置里重新填写网关令牌",
	}
	ErrNotFound = &Error{
		Status:  404,
		Code:    CodeNotFound,
		Message: "资源不存在",
	}
	// ErrInvalidRequest 用于客户端传了不合法参数（缺 id、url 不是 http 等）。
	// 02 文档 I 节没有这一条，是因为阶段一还没有带参数的接口；
	// 参数错误必须能和 404/502 区分开，否则 App 无法定位是自己传错了。
	ErrInvalidRequest = &Error{
		Status:  400,
		Code:    CodeInvalidRequest,
		Message: "请求参数不正确",
	}
	ErrRateLimited = &Error{
		Status:  429,
		Code:    CodeRateLimited,
		Message: "请求太频繁",
		Hint:    "等几秒再试",
	}
	ErrUpstreamUnreachable = &Error{
		Status:  502,
		Code:    CodeUpstreamUnreachable,
		Message: "连不上音乐下载服务",
		Hint:    "检查 NAS 上的 music-dl 是否在运行",
	}
	ErrUpstreamTimeout = &Error{
		Status:  504,
		Code:    CodeUpstreamTimeout,
		Message: "音乐源响应太慢",
		Hint:    "稍后重试",
	}
	ErrUpstreamAuthFailed = &Error{
		Status:  503,
		Code:    CodeUpstreamAuthFailed,
		Message: "服务器下载账号失效",
		Hint:    "检查网关的 MUSICDL_ADMIN_USERNAME / MUSICDL_ADMIN_PASSWORD",
	}
	ErrUpstreamParseFailed = &Error{
		Status:  424,
		Code:    CodeUpstreamParseFailed,
		Message: "音乐源页面结构变了",
		Hint:    "需要更新网关版本（上游改版）",
	}
	ErrUpstreamUnplayable = &Error{
		Status:  422,
		Code:    CodeUpstreamUnplayable,
		Message: "这首歌在所有平台都取不到音源",
		Hint:    "换个关键词搜同名歌曲",
	}
	ErrInternal = &Error{
		Status:  500,
		Code:    CodeInternal,
		Message: "网关内部错误",
	}
	ErrConflict = &Error{
		Status:  409,
		Code:    CodeConflict,
		Message: "这份备份已被其它设备更新",
		Hint:    "重新读取后再写一次",
	}
	// ErrStateStorage 表示网关没地方存 App 的备份。
	// 这是**部署缺配置**，不是服务坏了：容器默认没有数据卷，
	// 必须显式给 /data 挂一个卷并把 GATEWAY_DATA_DIR 指过去，
	// 否则容器重建一次备份就没了，比没有备份更糟。
	ErrStateStorage = &Error{
		Status:  503,
		Code:    CodeStorageUnavailable,
		Message: "服务器没有开启数据目录，暂时存不了备份",
		Hint:    "给网关容器挂一个数据卷（/data），并设置 GATEWAY_DATA_DIR=/data，然后重启容器",
	}
	// ErrClientGone 表示客户端已断开（手机切网、用户取消），
	// 此时写响应没有意义，WriteError 会静默跳过。
	ErrClientGone = &Error{
		Status:  499,
		Code:    CodeInternal,
		Message: "客户端已断开",
	}
)

// As 便于 handler 判断任意错误链里是否是我们定义的业务错误。
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
