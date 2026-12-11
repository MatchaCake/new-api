package common

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"strings"
)

// Desk-remote tickets are off unless MATCHA_DESK_TICKETS_ENABLED is "true"
// and a signing seed is configured, either inline or (preferred for
// deployments) in a file:
//
//	MATCHA_DESK_TICKET_SEED_FILE  file holding the seed
//	MATCHA_DESK_TICKET_SEED       the seed itself
//
// The seed is the 32-byte Ed25519 seed in unpadded base64url (43 characters).
// It is a separate key from every other signing key of the site. Never pass
// the configured value to errors, API options or the logger.
func MatchaDeskSigningKey() ed25519.PrivateKey {
	if os.Getenv("MATCHA_DESK_TICKETS_ENABLED") != "true" {
		return nil
	}
	raw := os.Getenv("MATCHA_DESK_TICKET_SEED")
	if path := strings.TrimSpace(os.Getenv("MATCHA_DESK_TICKET_SEED_FILE")); path != "" {
		content, err := os.ReadFile(path)
		if err != nil || len(content) > 256 {
			return nil
		}
		raw = strings.TrimSpace(string(content))
	}
	if len(raw) != 43 {
		return nil
	}
	seed, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil
	}
	return ed25519.NewKeyFromSeed(seed)
}

func MatchaDeskTicketsEnabled() bool {
	return MatchaDeskSigningKey() != nil
}
