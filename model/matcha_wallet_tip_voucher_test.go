package model

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerifyWalletTipVoucher(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	_, foreign, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	keys := map[string]ed25519.PublicKey{"v1": public}

	type parts struct {
		claims jwt.MapClaims
		header map[string]any
		method jwt.SigningMethod
		key    any
	}
	build := func(change func(*parts)) string {
		p := parts{
			claims: jwt.MapClaims{
				"iss": "desk-pets", "aud": "new-api-tip", "jti": "tv_0123456789abcdefghijkl", "iat": now.Unix(), "exp": now.Unix() + 600,
				"payer": "au_aaaaaaaaaaaaaaaa", "payee": "au_bbbbbbbbbbbbbbbb", "pet_id": "pet_abcdefghijkl", "pet_version": 1,
				"pet_name": "小抹茶 🐾", "author_name": "画师",
			},
			header: map[string]any{"typ": "matcha-tip-voucher+jwt", "kid": "v1"},
			method: jwt.SigningMethodEdDSA, key: private,
		}
		if change != nil {
			change(&p)
		}
		token := jwt.NewWithClaims(p.method, p.claims)
		for name, value := range p.header {
			token.Header[name] = value
		}
		raw, err := token.SignedString(p.key)
		require.NoError(t, err)
		return raw
	}
	claim := func(name string, value any) func(*parts) {
		return func(p *parts) {
			if value == nil {
				delete(p.claims, name)
			} else {
				p.claims[name] = value
			}
		}
	}
	header := func(name string, value any) func(*parts) { return func(p *parts) { p.header[name] = value } }

	voucher, err := VerifyWalletTipVoucher(build(nil), keys, now)
	require.NoError(t, err)
	assert.Equal(t, &WalletTipVoucher{Issuer: "desk-pets", Audience: "new-api-tip", Jti: "tv_0123456789abcdefghijkl", IssuedAt: now.Unix(), ExpiresAt: now.Unix() + 600,
		Payer: "au_aaaaaaaaaaaaaaaa", Payee: "au_bbbbbbbbbbbbbbbb", PetId: "pet_abcdefghijkl", PetVersion: 1, PetName: "小抹茶 🐾", AuthorName: "画师"}, voucher)

	// Clocks may differ by 30 seconds.
	for offset, valid := range map[int]bool{-31: false, -30: true, 629: true, 630: false} {
		_, err := VerifyWalletTipVoucher(build(nil), keys, now.Add(time.Duration(offset)*time.Second))
		assert.Equal(t, valid, err == nil, "%d seconds after issue", offset)
	}

	for _, name := range []string{"👩\u200d🎨", "می\u200cخواهم", "🏴\U000e0067\U000e0062\U000e0065\U000e006e\U000e0067\U000e007f", "a\u00adb", `<&">`, strings.Repeat("字", 64)} {
		_, err := VerifyWalletTipVoucher(build(claim("author_name", name)), keys, now)
		assert.NoError(t, err, "%q", name)
	}

	good := build(nil)
	segments := strings.Split(good, ".")
	none := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"matcha-tip-voucher+jwt","kid":"v1"}`))
	bad := map[string]string{
		"foreign key":      build(func(p *parts) { p.key = foreign }),
		"unknown kid":      build(header("kid", "v2")),
		"kid not a string": build(header("kid", 1)),
		"ticket type":      build(header("typ", "matcha-desk-ticket+jwt")),
		"plain type":       build(header("typ", "JWT")),
		"critical header":  build(header("crit", []string{"x"})),
		"HMAC with the public key": build(func(p *parts) {
			p.method, p.key = jwt.SigningMethodHS256, []byte(public)
		}),
		"no algorithm":     none + "." + segments[1] + ".",
		"no signature":     segments[0] + "." + segments[1] + ".",
		"padded signature": good + "==",
		"two parts":        segments[0] + "." + segments[1],
		"trailing space":   good + " ",
		"too long":         build(claim("pet_name", strings.Repeat("a", 5000))),
	}
	for name, change := range map[string][2]any{
		"issuer":              {"iss", "new-api"},
		"audience":            {"aud", "matcha-desk-pets"},
		"audience list":       {"aud", []string{"new-api-tip", "x"}},
		"no jti":              {"jti", nil},
		"jti form":            {"jti", "tv_short"},
		"jti prefix":          {"jti", "xx_0123456789abcdefghijkl"},
		"no iat":              {"iat", nil},
		"no exp":              {"exp", nil},
		"exp before iat":      {"exp", now.Unix() - 1},
		"lives too long":      {"exp", now.Unix() + 601},
		"iat as text":         {"iat", "1800000000"},
		"no payer":            {"payer", nil},
		"payer form":          {"payer", "au_AAAAAAAAAAAAAAAA"},
		"payer line break":    {"payer", "au_aaaaaaaaaaaaaaaa\n"},
		"payee account id":    {"payee", "7"},
		"payee as number":     {"payee", 7},
		"pet form":            {"pet_id", "pet_1"},
		"version zero":        {"pet_version", 0},
		"version fraction":    {"pet_version", 1.5},
		"version huge":        {"pet_version", 1 << 40},
		"no pet name":         {"pet_name", nil},
		"empty author":        {"author_name", ""},
		"author too long":     {"author_name", strings.Repeat("字", 65)},
		"name with line":      {"pet_name", "a\nb"},
		"name with direction": {"pet_name", "a\u202eb"},
		"name with isolate":   {"pet_name", "a\u2067b"},
		"line separator":      {"author_name", "a\u2028b"},
		"C1 control":          {"author_name", "a\u0085b"},
	} {
		bad[name] = build(claim(change[0].(string), change[1]))
	}
	for name, raw := range bad {
		_, err := VerifyWalletTipVoucher(raw, keys, now)
		assert.ErrorIs(t, err, ErrWalletTipVoucher, name)
	}
	_, err = VerifyWalletTipVoucher(good, nil, now)
	assert.ErrorIs(t, err, ErrWalletTipVoucher, "no keys")
}
