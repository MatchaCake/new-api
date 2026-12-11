package common

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMatchaDeskSigningKeyConfiguration(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	seed := base64.RawURLEncoding.EncodeToString(key.Seed())
	file := filepath.Join(t.TempDir(), "desk-ticket.seed")
	require.NoError(t, os.WriteFile(file, []byte(seed+"\n"), 0o600))
	bad := filepath.Join(t.TempDir(), "bad.seed")
	require.NoError(t, os.WriteFile(bad, []byte(base64.StdEncoding.EncodeToString(key.Seed())), 0o600))

	for _, tc := range []struct {
		name, enabled, inline, path string
		want                        bool
	}{
		{"off by default", "", "", "", false},
		{"seed without switch", "", seed, "", false},
		{"switch without seed", "true", "", "", false},
		{"switch spelled differently", "1", seed, "", false},
		{"inline seed", "true", seed, "", true},
		{"padded or standard base64 is refused", "true", base64.StdEncoding.EncodeToString(key.Seed()), "", false},
		{"seed file", "true", "", file, true},
		{"file wins over inline", "true", "invalid", file, true},
		{"unreadable file does not fall back", "true", seed, filepath.Join(t.TempDir(), "missing"), false},
		{"malformed file", "true", "", bad, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MATCHA_DESK_TICKETS_ENABLED", tc.enabled)
			t.Setenv("MATCHA_DESK_TICKET_SEED", tc.inline)
			t.Setenv("MATCHA_DESK_TICKET_SEED_FILE", tc.path)
			got := MatchaDeskSigningKey()
			require.Equal(t, tc.want, got != nil)
			require.Equal(t, tc.want, MatchaDeskTicketsEnabled())
			if tc.want {
				require.Equal(t, key.Seed(), got.Seed())
			}
		})
	}
}
