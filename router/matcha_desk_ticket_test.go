package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestMatchaDeskTicketRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.MatchaDeskPaidEligibility{}))
	engine := gin.New()
	SetApiRouter(engine)
	send := func(credential, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/user/self/desk-remote-ticket", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	seed := base64.RawURLEncoding.EncodeToString(key.Seed())
	for _, config := range [][2]string{{"", ""}, {"false", seed}, {"true", ""}, {"true", "invalid"}} {
		t.Setenv("MATCHA_DESK_TICKETS_ENABLED", config[0])
		t.Setenv("MATCHA_DESK_TICKET_SEED", config[1])
		response := send("", "{}")
		require.Equal(t, 503, response.Code)
		require.Contains(t, response.Body.String(), "disabled")
		require.Contains(t, response.Header().Get("Cache-Control"), "no-store")
	}
	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "true")
	t.Setenv("MATCHA_DESK_TICKET_SEED", seed)
	require.Equal(t, 401, send("", "{}").Code)
	for i, tc := range []struct {
		name string
		role int
		paid bool
	}{
		{"desk", common.RoleCommonUser, true}, {"desk-admin", common.RoleAdminUser, false}, {"desk-root", common.RoleRootUser, false},
	} {
		user := model.User{Id: 12001 + i, Username: tc.name, Role: tc.role, Group: "default", Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "dk" + strconv.Itoa(i)}
		require.NoError(t, model.DB.Create(&user).Error)
		bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "desk-ticket-test")
		require.NoError(t, err)
		if tc.paid {
			require.NoError(t, model.DB.Create(&model.MatchaDeskPaidEligibility{UserId: user.Id, Source: "external"}).Error)
		}
		devicePub, _, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		// The issuer derives all claims from its authenticated session and database.
		deviceBody := `{"paid":true,"sub":"999","aud":"other","device":"` + base64.RawURLEncoding.EncodeToString(devicePub) + `"}`
		issued := send(bundle.AccessToken, deviceBody)
		require.Equal(t, 200, issued.Code)
		var response struct {
			Data struct {
				Ticket string `json:"ticket"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(issued.Body.Bytes(), &response))
		parsed, err := jwt.Parse(response.Data.Ticket, func(*jwt.Token) (any, error) { return pub, nil }, jwt.WithValidMethods([]string{"EdDSA"}))
		require.NoError(t, err)
		require.Equal(t, tc.paid, parsed.Claims.(jwt.MapClaims)["paid"])
		require.Equal(t, strconv.Itoa(user.Id), parsed.Claims.(jwt.MapClaims)["sub"])
		// A profile token is valid elsewhere in the dashboard but cannot mint a ticket.
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		pat := model.UserAccessToken{Name: "desk-test", TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
		require.NoError(t, pat.SetScopes([]string{"profile:read"}))
		require.NoError(t, model.CreateUserAccessToken(user.Id, &pat, service.AccessTokenMaxPerUser))
		require.Equal(t, 403, send(raw, deviceBody).Code)
		// Invalid device requests still spend the account's remaining allowance.
		for range 11 {
			require.Equal(t, 400, send(bundle.AccessToken, `{"device":"invalid"}`).Code)
		}
		require.Equal(t, 429, send(bundle.AccessToken, "{}").Code)
	}
}
