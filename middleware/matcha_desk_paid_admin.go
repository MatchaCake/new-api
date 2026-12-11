package middleware

// fork: the desk-remote test-account routes follow the same access-token
// scope as the existing administrator user-management routes.
func init() {
	for _, route := range []string{
		"POST /api/matcha/desk-remote/admin/test-accounts/:id",
		"DELETE /api/matcha/desk-remote/admin/test-accounts/:id",
		"POST /api/matcha/desk-remote/admin/paid/:id",
	} {
		accessTokenRouteRules[route] = accessTokenScopeRule("user:write")
	}
}
