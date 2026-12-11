package controller

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestMatchaDeskSignedClaims(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	device := base64.RawURLEncoding.EncodeToString(pub)
	require.True(t, validDeskDevice(device))
	for _, bad := range []string{"", device + "=", device[:42], device + "\n"} {
		require.False(t, validDeskDevice(bad))
	}
	now := time.Now().Truncate(time.Second)
	seen := make(map[string]bool)
	for _, paid := range []bool{false, true, true} {
		raw, err := signDeskTicket(key, 42, device, paid, now)
		require.NoError(t, err)
		token, err := jwt.Parse(raw, func(*jwt.Token) (any, error) { return pub, nil },
			jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithAudience("matcha-desk-remote"), jwt.WithIssuer("new-api"))
		require.NoError(t, err)
		require.Equal(t, "matcha-desk-ticket+jwt", token.Header["typ"])
		claims := token.Claims.(jwt.MapClaims)
		require.Equal(t, "42", claims["sub"])
		require.Equal(t, device, claims["device"])
		require.Equal(t, paid, claims["paid"])
		require.Equal(t, float64(now.Unix()), claims["iat"])
		require.Equal(t, float64(now.Unix()+120), claims["exp"])
		nonce := claims["jti"].(string)
		require.True(t, validDeskDevice(nonce))
		require.False(t, seen[nonce])
		seen[nonce] = true
	}
}
