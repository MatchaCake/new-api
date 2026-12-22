package common

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"regexp"
	"strings"
)

// Fork (抹茶公益站): public keys of the desk-pets service, two separate sets.
//
//	MATCHA_PETS_STATUS_PUBLIC_KEYS   signs account-state queries
//	MATCHA_PETS_VOUCHER_PUBLIC_KEYS  signs tip vouchers
//
// Each value is "kid:key[,kid:key]", at most two entries so a key can be
// replaced without a gap; key is the 32-byte Ed25519 public key in unpadded
// base64url. Anything malformed makes the whole value count as not
// configured, so a typo switches the feature off instead of half on.
const (
	MatchaPetsStatusPublicKeysEnv  = "MATCHA_PETS_STATUS_PUBLIC_KEYS"
	MatchaPetsVoucherPublicKeysEnv = "MATCHA_PETS_VOUCHER_PUBLIC_KEYS"

	matchaPetsMaxPublicKeys = 2
)

var matchaPetsKidPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// MatchaPetsPublicKeys returns the keys configured in the environment
// variable env by key id, or nil when there is no usable configuration.
func MatchaPetsPublicKeys(env string) map[string]ed25519.PublicKey {
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return nil
	}
	keys := make(map[string]ed25519.PublicKey, matchaPetsMaxPublicKeys)
	for entry := range strings.SplitSeq(raw, ",") {
		kid, encoded, ok := strings.Cut(strings.TrimSpace(entry), ":")
		if !ok || !matchaPetsKidPattern.MatchString(kid) || keys[kid] != nil || len(keys) == matchaPetsMaxPublicKeys {
			return nil
		}
		key, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
		if err != nil || len(encoded) != 43 || len(key) != ed25519.PublicKeySize {
			return nil
		}
		keys[kid] = key
	}
	return keys
}

// LogMatchaPetsKeyProblems reports, once at startup, a variable that is set
// but unusable. It names the variable only, never its value.
func LogMatchaPetsKeyProblems(envs ...string) {
	for _, env := range envs {
		if strings.TrimSpace(os.Getenv(env)) != "" && MatchaPetsPublicKeys(env) == nil {
			SysError(LogText("%s is set but not usable, the feature it belongs to stays off", env))
		}
	}
}
