package sign

import (
	"errors"
	"strings"
	"testing"
)

type claims struct {
	Source string `json:"s"`
	ID     string `json:"i"`
	Exp    int64  `json:"e"`
}

func TestSignVerifyRoundTrip(t *testing.T) {
	s := NewSigner("gateway-token-0123456789")
	in := claims{Source: "local", ID: "abc", Exp: 1700000000}

	token, err := s.Sign(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(token, "+/=") {
		t.Errorf("令牌含 URL 不安全字符: %q", token)
	}
	if !strings.Contains(token, ".") {
		t.Errorf("令牌应为 payload.signature 结构: %q", token)
	}

	var out claims
	if err := s.Verify(token, &out); err != nil {
		t.Fatalf("校验失败: %v", err)
	}
	if out != in {
		t.Errorf("往返后不一致: %+v != %+v", out, in)
	}
}

func TestVerifyRejectsTamperedPayload(t *testing.T) {
	s := NewSigner("gateway-token-0123456789")
	token, err := s.Sign(claims{Source: "local", ID: "abc", Exp: 1700000000})
	if err != nil {
		t.Fatal(err)
	}

	// 换掉载荷但保留原签名：这是最典型的攻击方式（把 id 改成别人的歌）。
	_, sig, _ := strings.Cut(token, ".")
	other, _ := s.Sign(claims{Source: "local", ID: "EVIL", Exp: 1700000000})
	evilPayload, _, _ := strings.Cut(other, ".")

	var out claims
	err = s.Verify(evilPayload+"."+sig, &out)
	if !errors.Is(err, ErrBadSignature) {
		t.Fatalf("期望 ErrBadSignature，实际 %v", err)
	}
}

func TestVerifyRejectsTamperedSignature(t *testing.T) {
	s := NewSigner("gateway-token-0123456789")
	token, _ := s.Sign(claims{ID: "abc"})

	var out claims
	err := s.Verify(token[:len(token)-2]+"AA", &out)
	if !errors.Is(err, ErrBadSignature) && !errors.Is(err, ErrMalformed) {
		t.Fatalf("期望签名错误，实际 %v", err)
	}
}

func TestVerifyRejectsMalformed(t *testing.T) {
	s := NewSigner("gateway-token-0123456789")
	for _, tok := range []string{"", ".", "abc", "abc.def.ghi", "!!!.???"} {
		var out claims
		if err := s.Verify(tok, &out); err == nil {
			t.Errorf("%q 应校验失败", tok)
		}
	}
}

func TestDifferentSecretsDoNotInterop(t *testing.T) {
	a := NewSigner("token-a-0123456789")
	b := NewSigner("token-b-0123456789")

	token, _ := a.Sign(claims{ID: "abc"})
	var out claims
	if err := b.Verify(token, &out); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("换了密钥后应校验失败，实际 %v", err)
	}
}

// 同一份网关令牌必须派生出稳定密钥：否则网关重启后所有播放地址立刻失效。
func TestDerivationIsDeterministic(t *testing.T) {
	token, _ := NewSigner("same-token-0123456789").Sign(claims{ID: "x"})
	var out claims
	if err := NewSigner("same-token-0123456789").Verify(token, &out); err != nil {
		t.Fatalf("同一令牌重新派生后应能校验: %v", err)
	}
}
