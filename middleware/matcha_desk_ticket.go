package middleware

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

func init() {
	accessTokenRouteRules["POST /api/user/self/desk-remote-ticket"] = accessTokenSessionRule
	// Opened by the desk-pets service's signature, never by a user credential.
	accessTokenRouteRules["POST /api/matcha/desk-pets/account-states"] = accessTokenSessionRule
}

func MatchaDeskTicketGate(c *gin.Context) {
	if !common.MatchaDeskTicketsEnabled() {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "disabled"})
	}
}

// Independent of the dashboard's optional global limits, including for root.
func MatchaDeskTicketRateLimit() gin.HandlerFunc {
	return userRateLimitFactory(12, 60, "matcha:desk-ticket")
}
