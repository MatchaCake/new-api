package model

import (
	"crypto/ed25519"
	"errors"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

// Fork (抹茶公益站): tip vouchers. The desk-pets service signs one for a signed
// -in user who wants to tip the author of a pet that is public right now. It
// names payer, payee and pet, lives ten minutes and is spent at most once
// (unique voucher_jti), so tips can only go to authors of approved pets and
// the endpoint is no general transfer.

const (
	walletTipVoucherType     = "matcha-tip-voucher+jwt"
	walletTipVoucherIssuer   = "desk-pets"
	walletTipVoucherAudience = "new-api-tip"

	walletTipVoucherMaxLength = 4096
	walletTipVoucherMaxTTL    = 600
	walletTipVoucherLeeway    = 30 * time.Second
	walletTipNameMaxRunes     = 64
)

var (
	walletTipJtiPattern = regexp.MustCompile(`^tv_[A-Za-z0-9_-]{16,64}$`)
	matchaPetIdPattern  = regexp.MustCompile(`^pet_[a-z2-7]{12}$`)
)

// WalletTipVoucher is the claim set of a voucher. The audience is a plain
// string: a list of audiences does not decode.
type WalletTipVoucher struct {
	Issuer     string `json:"iss"`
	Audience   string `json:"aud"`
	Jti        string `json:"jti"`
	IssuedAt   int64  `json:"iat"`
	ExpiresAt  int64  `json:"exp"`
	Payer      string `json:"payer"`
	Payee      string `json:"payee"`
	PetId      string `json:"pet_id"`
	PetVersion int    `json:"pet_version"`
	PetName    string `json:"pet_name"`
	AuthorName string `json:"author_name"`
}

func (v WalletTipVoucher) GetIssuer() (string, error)  { return v.Issuer, nil }
func (v WalletTipVoucher) GetSubject() (string, error) { return v.Payer, nil }
func (v WalletTipVoucher) GetAudience() (jwt.ClaimStrings, error) {
	return jwt.ClaimStrings{v.Audience}, nil
}
func (v WalletTipVoucher) GetIssuedAt() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(v.IssuedAt, 0)), nil
}
func (v WalletTipVoucher) GetNotBefore() (*jwt.NumericDate, error) { return nil, nil }
func (v WalletTipVoucher) GetExpirationTime() (*jwt.NumericDate, error) {
	return jwt.NewNumericDate(time.Unix(v.ExpiresAt, 0)), nil
}

// VerifyWalletTipVoucher checks signature, lifetime and contents of a voucher
// at the time now.
func VerifyWalletTipVoucher(raw string, keys map[string]ed25519.PublicKey, now time.Time) (*WalletTipVoucher, error) {
	if len(raw) > walletTipVoucherMaxLength {
		return nil, ErrWalletTipVoucher
	}
	var voucher WalletTipVoucher
	_, err := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}), jwt.WithStrictDecoding(),
		jwt.WithIssuer(walletTipVoucherIssuer), jwt.WithAudience(walletTipVoucherAudience),
		jwt.WithIssuedAt(), jwt.WithExpirationRequired(), jwt.WithLeeway(walletTipVoucherLeeway),
		jwt.WithTimeFunc(func() time.Time { return now }),
	).ParseWithClaims(raw, &voucher, func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		key := keys[kid]
		if token.Header["typ"] != walletTipVoucherType || token.Header["crit"] != nil || key == nil {
			return nil, errors.New("unknown voucher type or key")
		}
		return key, nil
	})
	if err != nil || !voucher.wellFormed() {
		return nil, ErrWalletTipVoucher
	}
	return &voucher, nil
}

func (v WalletTipVoucher) wellFormed() bool {
	ttl := v.ExpiresAt - v.IssuedAt
	return v.IssuedAt > 0 && ttl > 0 && ttl <= walletTipVoucherMaxTTL &&
		walletTipJtiPattern.MatchString(v.Jti) &&
		ValidMatchaPublicId(v.Payer) && ValidMatchaPublicId(v.Payee) &&
		matchaPetIdPattern.MatchString(v.PetId) && v.PetVersion >= 1 && v.PetVersion <= 1_000_000 &&
		validWalletTipName(v.PetName) && validWalletTipName(v.AuthorName)
}

// ValidMatchaPetId reports whether id has the form of a pet number.
func ValidMatchaPetId(id string) bool {
	return matchaPetIdPattern.MatchString(id)
}

// validWalletTipName accepts 1 to 64 characters on one line. Control
// characters and those that change the text direction are refused; the other
// invisible ones are needed by some scripts and emoji. desk-pets has the
// stricter rules for names.
func validWalletTipName(name string) bool {
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > walletTipNameMaxRunes {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			return false
		}
	}
	return true
}

// peekWalletTipVoucher reads payee and pet of a voucher without checking it.
// Only used to compare a retried request with the tip its key already made: a
// retry must find that tip even after the voucher expired.
func peekWalletTipVoucher(raw string) (*WalletTipVoucher, bool) {
	if len(raw) > walletTipVoucherMaxLength {
		return nil, false
	}
	var voucher WalletTipVoucher
	_, _, err := jwt.NewParser().ParseUnverified(raw, &voucher)
	return &voucher, err == nil
}
