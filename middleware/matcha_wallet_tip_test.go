package middleware

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWalletTipRouteRules(t *testing.T) {
	for route, kind := range map[string]accessTokenRuleKind{
		"GET /api/user/self/wallet/tips":                     accessTokenRuleSession,
		"POST /api/user/self/wallet/tips":                    accessTokenRuleSession,
		"GET /api/user/self/wallet/tips/allowance":           accessTokenRuleSession,
		"GET /api/user/self/wallet/tips/by-key/:key":         accessTokenRuleSession,
		"POST /api/matcha/wallet-tips/admin/:tip_id/reverse": accessTokenRuleScope,
		"POST /api/matcha/wallet-tips/admin/freeze":          accessTokenRuleScope,
		"GET /api/matcha/wallet-tips/admin/summary":          accessTokenRuleScope,
	} {
		rule, declared := accessTokenRouteRules[route]
		assert.True(t, declared && rule.kind == kind, "%s: %+v", route, rule)
	}
}
