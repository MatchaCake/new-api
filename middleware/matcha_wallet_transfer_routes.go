package middleware

// Fork (抹茶公益站): wallet transfer-out moves paid balance out of the site, so
// only a real sign-in session may call it; personal access tokens are refused
// whatever their scopes.
func init() {
	accessTokenRouteRules["POST /api/user/self/wallet/transfer-out"] = accessTokenSessionRule
	accessTokenRouteRules["GET /api/user/self/wallet/transfers/:idempotency_key"] = accessTokenSessionRule
}
