package sign

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

// 独立复算一遍协议，避免只拿实现验证实现（改动签名逻辑时测试必须一起红）。
func expectedTK(token, label, value string) string {
	coverKey := hmac.New(sha256.New, []byte("musicdl-gateway/cover/v1"))
	coverKey.Write([]byte(token))
	mac := hmac.New(sha256.New, coverKey.Sum(nil))
	mac.Write([]byte(label + ":" + value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestCoverSignURL(t *testing.T) {
	token := "gateway-token-0123456789"
	raw := "https://p1.music.126.net/cover.jpg?param=300y300&x=1"
	s := NewCoverSigner(token)

	tk := s.SignValue(CoverLabelURL, raw)
	if tk != expectedTK(token, "url", raw) {
		t.Fatalf("tk = %q，与协议计算值不一致", tk)
	}
	if !s.VerifyValue(CoverLabelURL, raw, tk) {
		t.Fatal("正确签名应通过")
	}
	// 换一个 url 后同一 tk 必须失效，防止拿一个签名当万能钥匙。
	if s.VerifyValue(CoverLabelURL, raw+"x", tk) {
		t.Fatal("篡改 url 后签名应被拒绝")
	}
	// 标签不能串用。
	if s.VerifyValue(CoverLabelID, raw, tk) {
		t.Fatal("url 签名不应被当成 id 签名接受")
	}
}

func TestCoverSignID(t *testing.T) {
	token := "gateway-token-0123456789"
	s := NewCoverSigner(token)

	tk := s.SignValue(CoverLabelID, "abc-123")
	if tk != expectedTK(token, "id", "abc-123") {
		t.Fatalf("tk = %q，与协议计算值不一致", tk)
	}
	if !s.VerifyValue(CoverLabelID, "abc-123", tk) {
		t.Fatal("正确签名应通过")
	}
}

func TestCoverSignRejectsTampered(t *testing.T) {
	s := NewCoverSigner("gateway-token-0123456789")
	raw := "https://img.example.com/a.jpg"
	tk := s.SignValue(CoverLabelURL, raw)

	cases := map[string]string{
		"末位改动": tk[:len(tk)-1] + "A",
		"空签名":  "",
		"乱码":   "not-a-signature",
		"截断":   tk[:10],
	}
	for name, bad := range cases {
		if s.VerifyValue(CoverLabelURL, raw, bad) {
			t.Errorf("%s：应拒绝 %q", name, bad)
		}
	}
}

func TestCoverSignDiffersFromStreamSigner(t *testing.T) {
	// 两种用途的派生密钥必须不同，否则封面签名可能被拿去当流令牌的一部分。
	token := "gateway-token-0123456789"
	cover := NewCoverSigner(token)
	stream := NewSigner(token)
	if hmac.Equal(cover.key, stream.key) {
		t.Fatal("封面与流令牌的派生子密钥不应相同")
	}
}
