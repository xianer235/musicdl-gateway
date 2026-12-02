// Package sign 生成和校验短期签名令牌。
//
// 用途：App 请求 /api/play 时网关签发一个令牌，播放器拿它去 /api/stream 取音频。
// 为什么不用 Bearer 令牌：
//   - iOS 的 AVPlayer 设自定义请求头要走 AVURLAsset options，链路多一层坑；
//   - 签名令牌自带过期时间，从日志/浏览器历史里扒到的旧地址很快失效；
//   - URL 本身就是凭证，播放器、下载器、外部播放器都能直接用。
//
// 密钥不新增配置项，由 GATEWAY_TOKEN 经 HMAC 派生：
// 运维已经有两个密码要填，再加一个只会多一个出错点；而 GATEWAY_TOKEN
// 本来就只有网关和 App 知道，作为派生源强度足够。
package sign

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// 派生标签。改变它等于让所有已签发令牌失效，非必要不要动。
const derivationLabel = "musicdl-gateway/stream-token/v1"

var (
	// ErrMalformed 表示令牌不是 "payload.signature" 结构，或 base64 解不开。
	ErrMalformed = errors.New("令牌格式不正确")
	// ErrBadSignature 表示签名对不上（被篡改，或密钥已变更）。
	ErrBadSignature = errors.New("令牌签名不匹配")
)

// Signer 持有派生后的签名密钥，可安全并发使用。
type Signer struct {
	key []byte
}

// NewSigner 从网关令牌派生签名密钥。
//
// 用 HMAC(固定标签, 网关令牌) 而不是直接拿令牌当 key：
// 这样同一份令牌在不同用途（未来可能还有一次性上传凭证）下派生出不同密钥，
// 一种用途的令牌无法冒充另一种。
func NewSigner(gatewayToken string) *Signer {
	mac := hmac.New(sha256.New, []byte(derivationLabel))
	mac.Write([]byte(gatewayToken))
	return &Signer{key: mac.Sum(nil)}
}

// Sign 把任意结构序列化后签名，返回 "payload.signature"。
//
// 用 RawURLEncoding（无填充、URL 安全）：令牌要放进 URL path，
// 标准 base64 的 "+" "/" "=" 在 path 里会带来转义麻烦。
func (s *Signer) Sign(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.mac(payload)), nil
}

// Verify 校验签名并反序列化到 v。调用方需自行检查载荷里的过期时间。
func (s *Signer) Verify(token string, v any) error {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || payload == "" || sig == "" {
		return ErrMalformed
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return ErrMalformed
	}
	// 常量时间比较，避免通过响应时间差逐字节猜签名。
	if !hmac.Equal(got, s.mac(payload)) {
		return ErrBadSignature
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ErrMalformed
	}
	return json.Unmarshal(raw, v)
}

func (s *Signer) mac(payload string) []byte {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(payload))
	return mac.Sum(nil)
}
