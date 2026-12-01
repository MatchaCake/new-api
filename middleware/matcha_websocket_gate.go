package middleware

// Fork-only (抹茶公益站): the WebSocket model entries are closed unless
// matcha_websocket.enabled is on (default off).
//
// GET /v1/responses (Responses over WebSocket) and /v1/realtime had no use on
// the live site, yet a connection is accepted with only a valid API key, its
// read loop has no idle timeout and nothing caps connections per account.
// Closing the two paths is the smallest change; when they are opened again,
// each connection holds one of the account's in-flight slots
// (matcha_concurrency) for its lifetime.

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

// ErrorCodeWebSocketDisabled is the stable error code of the refusal.
const ErrorCodeWebSocketDisabled = "websocket_disabled"

// MatchaWebSocketEntryGate refuses the WebSocket entries while they are off.
func MatchaWebSocketEntryGate() gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		isEntry := path == "/v1/realtime" || (path == "/v1/responses" && c.Request.Method == http.MethodGet)
		if !isEntry || operation_setting.GetMatchaWebSocketSetting().Enabled {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{
			"message": common.MessageWithRequestId("本站没有开放 WebSocket 接口，请改用 HTTP 接口（如 POST /v1/responses）。"+
				" WebSocket endpoints are disabled on this site; use the HTTP endpoints (such as POST /v1/responses).", c.GetString(common.RequestIdKey)),
			"type": "invalid_request_error",
			"code": ErrorCodeWebSocketDisabled,
		}})
	}
}
