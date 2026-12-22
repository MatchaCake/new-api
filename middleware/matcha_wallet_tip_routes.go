package middleware

import "github.com/gin-gonic/gin"

// Fork (抹茶公益站): tips move balance to another account, so only a real
// sign-in session reaches the user routes; personal access tokens are refused
// whatever their scopes. The administrator routes follow the scopes of the
// existing user and billing management.
func init() {
	for _, route := range []string{
		"GET /api/user/self/wallet/tips",
		"POST /api/user/self/wallet/tips",
		"GET /api/user/self/wallet/tips/allowance",
		"GET /api/user/self/wallet/tips/by-key/:key",
	} {
		accessTokenRouteRules[route] = accessTokenSessionRule
	}
	accessTokenRouteRules["POST /api/matcha/wallet-tips/admin/:tip_id/reverse"] = accessTokenScopeRule("user:write")
	accessTokenRouteRules["POST /api/matcha/wallet-tips/admin/freeze"] = accessTokenScopeRule("user:write")
	accessTokenRouteRules["GET /api/matcha/wallet-tips/admin/summary"] = accessTokenScopeRule("billing:read")
}

// Per account, not per address: requests over the mainland line all arrive
// from the CDN's addresses.
func MatchaWalletTipRateLimit() gin.HandlerFunc {
	return userRateLimitFactory(10, 60, "matcha:wallet-tip")
}

func MatchaWalletTipReadRateLimit() gin.HandlerFunc {
	return userRateLimitFactory(60, 60, "matcha:wallet-tip-read")
}
