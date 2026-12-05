package model

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
)

// Fork (抹茶公益站): signed receipts for wallet transfers.
//
// The destination service (Matcha Camera) credits a transfer only after it
// has verified the receipt with the site's Ed25519 public key, so it never
// needs any site credential beyond the user's own login. The private key is
// configured outside the database and the repository:
//
//	MATCHA_WALLET_TRANSFER_SIGNING_KEY_FILE  path to a PKCS#8 PEM Ed25519 key
//	                                         (openssl genpkey -algorithm ed25519)
//	MATCHA_WALLET_TRANSFER_SIGNING_KEY       the same PEM text, or the 32-byte
//	                                         seed in base64
//
// Without a key the transfer endpoints answer "disabled" whatever the options
// say, and nothing is debited. See docs/matcha/wallet-transfer.md.

const (
	WalletTransferSigningKeyFileEnv = "MATCHA_WALLET_TRANSFER_SIGNING_KEY_FILE"
	WalletTransferSigningKeyEnv     = "MATCHA_WALLET_TRANSFER_SIGNING_KEY"

	// walletTransferSignContext is prefixed to the receipt bytes before
	// signing so the key cannot be used to sign anything else by accident.
	walletTransferSignContext = "matcha-wallet-transfer-v1\n"
)

type walletTransferSigner struct {
	key ed25519.PrivateKey
	kid string
}

var (
	walletTransferSignerOnce sync.Once
	walletTransferSignerMu   sync.RWMutex
	walletTransferSignerCur  *walletTransferSigner
)

func loadWalletTransferSigner() {
	walletTransferSignerOnce.Do(func() {
		key, err := walletTransferKeyFromEnv()
		if err != nil {
			// Never print key material; the error text only names the problem.
			logWalletTransferKeyProblem(err)
			return
		}
		if key != nil {
			setWalletTransferSigningKey(key)
		}
	})
}

func walletTransferKeyFromEnv() (ed25519.PrivateKey, error) {
	if path := strings.TrimSpace(os.Getenv(WalletTransferSigningKeyFileEnv)); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, errors.New("cannot read " + WalletTransferSigningKeyFileEnv)
		}
		return ParseWalletTransferSigningKey(string(raw))
	}
	if raw := strings.TrimSpace(os.Getenv(WalletTransferSigningKeyEnv)); raw != "" {
		return ParseWalletTransferSigningKey(raw)
	}
	return nil, nil
}

// ParseWalletTransferSigningKey accepts a PKCS#8 PEM Ed25519 private key or a
// base64 32-byte seed.
func ParseWalletTransferSigningKey(raw string) (ed25519.PrivateKey, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "-----BEGIN") {
		block, _ := pem.Decode([]byte(raw))
		if block == nil {
			return nil, errors.New("wallet transfer signing key: bad PEM")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("wallet transfer signing key: not PKCS#8")
		}
		key, ok := parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("wallet transfer signing key: not Ed25519")
		}
		return key, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if seed, err := enc.DecodeString(raw); err == nil {
			if len(seed) != ed25519.SeedSize {
				return nil, errors.New("wallet transfer signing key: seed must be 32 bytes")
			}
			return ed25519.NewKeyFromSeed(seed), nil
		}
	}
	return nil, errors.New("wallet transfer signing key: neither PEM nor base64")
}

// SetWalletTransferSigningKey installs key (nil removes it). Production
// loads the key once from the environment; tests install their own.
func SetWalletTransferSigningKey(key ed25519.PrivateKey) {
	loadWalletTransferSigner()
	setWalletTransferSigningKey(key)
}

func setWalletTransferSigningKey(key ed25519.PrivateKey) {
	walletTransferSignerMu.Lock()
	defer walletTransferSignerMu.Unlock()
	if key == nil {
		walletTransferSignerCur = nil
		return
	}
	walletTransferSignerCur = &walletTransferSigner{key: key, kid: WalletTransferKeyId(key.Public().(ed25519.PublicKey))}
}

func currentWalletTransferSigner() *walletTransferSigner {
	loadWalletTransferSigner()
	walletTransferSignerMu.RLock()
	defer walletTransferSignerMu.RUnlock()
	return walletTransferSignerCur
}

// WalletTransferSigningReady reports whether receipts can be signed. Transfers
// are refused before anything is debited when it is false.
func WalletTransferSigningReady() bool {
	return currentWalletTransferSigner() != nil
}

// WalletTransferKeyId names a public key: the first 8 bytes of its SHA-256,
// in hex. Receipts carry it so the destination can rotate keys.
func WalletTransferKeyId(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// WalletTransferReceipt is the signed statement handed to the destination.
// The JSON text is signed as is; verifiers must check the signature over the
// exact receipt string before parsing it.
type WalletTransferReceipt struct {
	Version        int    `json:"v"`
	KeyId          string `json:"kid"`
	TransferId     string `json:"transfer_id"`
	UserId         int    `json:"user_id"`
	Destination    string `json:"destination"`
	IdempotencyKey string `json:"idempotency_key"`
	Quota          int    `json:"quota"`
	QuotaPerUnit   int    `json:"quota_per_unit"`
	CreatedAt      int64  `json:"created_at"`
}

// SignWalletTransfer returns the receipt text and its base64 signature. Ed25519
// is deterministic, so a replay or a later query returns the same bytes.
func SignWalletTransfer(t *MatchaWalletTransfer) (receipt string, signature string, err error) {
	signer := currentWalletTransferSigner()
	if signer == nil {
		return "", "", ErrWalletTransferUnavailable
	}
	body, err := json.Marshal(WalletTransferReceipt{
		Version:        1,
		KeyId:          signer.kid,
		TransferId:     t.TransferId,
		UserId:         t.UserId,
		Destination:    t.Destination,
		IdempotencyKey: t.IdempotencyKey,
		Quota:          t.Quota,
		QuotaPerUnit:   t.QuotaPerUnit,
		CreatedAt:      t.CreatedAt,
	})
	if err != nil {
		return "", "", err
	}
	sig := ed25519.Sign(signer.key, append([]byte(walletTransferSignContext), body...))
	return string(body), base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyWalletTransferReceipt checks a receipt the way a destination should.
// It exists for tests and for the documentation's reference.
func VerifyWalletTransferReceipt(pub ed25519.PublicKey, receipt string, signature string) bool {
	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, append([]byte(walletTransferSignContext), receipt...), sig)
}

func logWalletTransferKeyProblem(err error) {
	common.SysError(common.LogText("wallet transfer signing key not loaded, transfers stay off: %s", err.Error()))
}
