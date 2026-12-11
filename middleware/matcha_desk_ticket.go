package middleware

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

func init() {
	accessTokenRouteRules["POST /api/user/self/desk-remote-ticket"] = accessTokenSessionRule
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
