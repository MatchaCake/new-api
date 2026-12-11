package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestMatchaDeskPaidAdminRoutes(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}))
	require.NoError(t, model.PrepareMatchaDeskPaidSchema())
	engine := gin.New()
	SetApiRouter(engine)
	send := func(method, path, credential string, operator int) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("New-Api-User", strconv.Itoa(operator))
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w
	}
	newUser := func(id, role int) model.User {
		user := model.User{Id: id, Username: "desk-admin-" + strconv.Itoa(id), Role: role, Group: "default",
			Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "dka" + strconv.Itoa(id)}
		require.NoError(t, model.DB.Create(&user).Error)
		return user
	}
	session := func(user model.User) string {
		bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "desk-admin-test")
		require.NoError(t, err)
		return bundle.AccessToken
	}
	token := func(user model.User, scope string) string {
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		pat := model.UserAccessToken{Name: "desk-" + scope, TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
		require.NoError(t, pat.SetScopes([]string{scope}))
		require.NoError(t, model.CreateUserAccessToken(user.Id, &pat, service.AccessTokenMaxPerUser))
		return raw
	}
	admin := newUser(13001, common.RoleAdminUser)
	ordinary := newUser(13002, common.RoleCommonUser)
	target := newUser(13003, common.RoleCommonUser)
	second := newUser(13004, common.RoleCommonUser)
	adminSession := session(admin)
	markPath := "/api/matcha/desk-remote/admin/test-accounts/" + strconv.Itoa(target.Id)
	paidPath := "/api/matcha/desk-remote/admin/paid/" + strconv.Itoa(target.Id)

	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "")
	require.Equal(t, http.StatusServiceUnavailable, send(http.MethodPost, markPath, adminSession, admin.Id).Code)

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "true")
	t.Setenv("MATCHA_DESK_TICKET_SEED", base64.RawURLEncoding.EncodeToString(key.Seed()))

	require.Equal(t, http.StatusForbidden, send(http.MethodPost, markPath, session(ordinary), ordinary.Id).Code)
	require.Equal(t, http.StatusForbidden, send(http.MethodPost, markPath, token(admin, "profile:read"), admin.Id).Code)
	require.Equal(t, http.StatusConflict, send(http.MethodPost, paidPath, adminSession, admin.Id).Code)
	require.Equal(t, http.StatusOK, send(http.MethodPost, markPath, adminSession, admin.Id).Code)
	require.Equal(t, http.StatusOK, send(http.MethodPost, paidPath, adminSession, admin.Id).Code)
	paid, err := model.MatchaDeskEverPaid(target.Id)
	require.NoError(t, err)
	require.True(t, paid)
	// A granted test account keeps its marker and its lifetime qualification.
	require.Equal(t, http.StatusConflict, send(http.MethodDelete, markPath, adminSession, admin.Id).Code)

	// The administrator user-management scope works for operator scripts.
	writer := token(admin, "user:write")
	secondMark := "/api/matcha/desk-remote/admin/test-accounts/" + strconv.Itoa(second.Id)
	require.Equal(t, http.StatusOK, send(http.MethodPost, secondMark, writer, admin.Id).Code)
	require.Equal(t, http.StatusOK, send(http.MethodDelete, secondMark, writer, admin.Id).Code)

	var audits int64
	require.NoError(t, model.DB.Model(&model.MatchaDeskAdminAudit{}).Where("operator_id = ?", admin.Id).Count(&audits).Error)
	require.EqualValues(t, 4, audits)
	var operationLogs int64
	require.NoError(t, model.DB.Model(&model.AuditLog{}).Where("user_id = ? AND route LIKE ?", admin.Id, "/api/matcha/desk-remote/admin/%").Count(&operationLogs).Error)
	require.GreaterOrEqual(t, operationLogs, int64(6))
}
