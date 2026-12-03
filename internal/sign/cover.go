package sign

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
)

// 封面签名专用的派生标签。
//
// 与流令牌分开：流令牌会过期，封面签名长期有效。
// 两者用不同派生子密钥，一种用途的签名无法冒充另一种。
const coverDerivationLabel = "musicdl-gateway/cover/v1"

// 被签名的值有两种形态，标签必须和 App 端完全一致。
const (
	CoverLabelURL = "url"
	CoverLabelID  = "id"
)

// CoverSigner 生成和校验 /api/cover 的 tk 查询参数。
//
// 为什么需要它：播放页的封面由 AVPlayer / 锁屏卡直接加载，
// 这些系统组件带不了 Authorization 头，只能用 URL 里的签名证明身份。
type CoverSigner struct {
	key []byte
}

// NewCoverSigner 从网关令牌派生封面签名密钥。
//
// 按协议固定为 HMAC-SHA256(key = 派生标签, message = GATEWAY_TOKEN)，
// key 与 message 的顺序不能反，否则 App 端算出的 tk 全部对不上。
func NewCoverSigner(gatewayToken string) *CoverSigner {
	mac := hmac.New(sha256.New, []byte(coverDerivationLabel))
	mac.Write([]byte(gatewayToken))
	return &CoverSigner{key: mac.Sum(nil)}
}

// SignValue 对 "label:value" 签名，返回 base64url（无填充）字符串。
//
// label 用 url / id 区分「按原始图片地址」与「按本地曲目 id」两种形态；
// value 必须是未转义的原始值，即服务端从 Query().Get() 拿到的那个字符串。
func (s *CoverSigner) SignValue(label, value string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(label))
	mac.Write([]byte(":"))
	mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyValue 常量时间校验签名。
//
// 空值一律拒绝：否则空 url/id 配上一个合法长度的伪造 tk 会走进无意义的分支。
func (s *CoverSigner) VerifyValue(label, value, tk string) bool {
	if value == "" || tk == "" {
		return false
	}
	expected := s.SignValue(label, value)
	return subtle.ConstantTimeCompare([]byte(tk), []byte(expected)) == 1
}
