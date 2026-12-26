package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestVerifyLimitPerUserAndLoginLimitPerIP(t *testing.T) {
	enabled, limit := common.CriticalRateLimitEnable, common.CriticalRateLimitNum
	t.Cleanup(func() {
		common.CriticalRateLimitEnable, common.CriticalRateLimitNum = enabled, limit
	})
	common.CriticalRateLimitEnable, common.CriticalRateLimitNum = true, 2
	s := newTipRouterTest(t)

	// Use a fresh documentation address on each run. The in-memory limiter
	// survives rebuilding the router.
	addr := fmt.Sprintf("[2001:db8::%x:%x]:80", s.nextId>>16, s.nextId&0xffff)
	post := func(path, session, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.RemoteAddr = addr
		req.Header.Set("Content-Type", "application/json")
		if session != "" {
			req.Header.Set("Authorization", "Bearer "+session)
		}
		w := httptest.NewRecorder()
		s.engine.ServeHTTP(w, req)
		return w
	}

	body := fmt.Sprintf(`{"method":"password","scope":"2fa.setup","password":%q}`, tipPassword)
	var session string
	for range 4 {
		session = s.user(common.RoleCommonUser, 0).session
		for range common.CriticalRateLimitNum {
			w := post("/api/verify", session, body)
			require.Equal(t, http.StatusOK, w.Code)
			require.NotEmpty(t, gjson.GetBytes(w.Body.Bytes(), "data.proof_token").String())
		}
		limited := post("/api/verify", session, body)
		require.Equal(t, http.StatusTooManyRequests, limited.Code)
		require.NotEmpty(t, limited.Header().Get("Retry-After"))
		require.Equal(t, http.StatusTooManyRequests, post("/api/user/passkey/verify/begin", session, "{}").Code)
		require.Equal(t, http.StatusTooManyRequests, post("/api/user/2fa/setup", session, "{}").Code)
	}

	for range common.CriticalRateLimitNum {
		require.Equal(t, http.StatusOK, post("/api/user/login", "", "{}").Code)
	}
	require.Equal(t, http.StatusTooManyRequests, post("/api/user/login", "", "{}").Code)
	// Changing the address restores the login allowance only.
	addr = fmt.Sprintf("[2001:db8:1::%x:%x]:80", s.nextId>>16, s.nextId&0xffff)
	require.Equal(t, http.StatusOK, post("/api/user/login", "", "{}").Code)
	require.Equal(t, http.StatusTooManyRequests, post("/api/verify", session, body).Code)
}
