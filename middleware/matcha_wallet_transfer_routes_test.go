package middleware

import "testing"

// Personal access tokens must never reach the transfer endpoints.
func TestWalletTransferRoutesRefuseAccessTokens(t *testing.T) {
	for _, route := range []string{
		"POST /api/user/self/wallet/transfer-out",
		"GET /api/user/self/wallet/transfers/:idempotency_key",
	} {
		rule, ok := accessTokenRouteRules[route]
		if !ok || rule.kind != accessTokenRuleSession {
			t.Fatalf("%s: want session-only rule, got %+v (declared %v)", route, rule, ok)
		}
	}
}
