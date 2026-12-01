package middleware

// Fork (抹茶公益站): the trial-pack order route creates a payment order, so a
// personal access token needs the same wallet:write scope as POST /api/user/pay.
func init() {
	accessTokenRouteRules["POST /api/user/trial-pack/pay"] = accessTokenScopeRule("wallet:write")
}
