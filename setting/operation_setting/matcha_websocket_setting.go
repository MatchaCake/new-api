package operation_setting

import "github.com/QuantumNous/new-api/setting/config"

// Fork (抹茶公益站): whether the WebSocket model entries (GET /v1/responses
// upgrade and /v1/realtime) are open. Stored as matcha_websocket.<field>;
// change with PUT /api/option/.
type MatchaWebSocketSetting struct {
	Enabled bool `json:"enabled"`
}

var matchaWebSocketSetting = MatchaWebSocketSetting{Enabled: false}

func init() {
	config.GlobalConfig.Register("matcha_websocket", &matchaWebSocketSetting)
}

// GetMatchaWebSocketSetting returns a copy of the current options.
func GetMatchaWebSocketSetting() MatchaWebSocketSetting {
	return matchaWebSocketSetting
}
