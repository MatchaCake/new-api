package operation_setting

import "github.com/QuantumNous/new-api/setting/config"

// Fork (抹茶公益站): request body limits for the /api routes. Anonymous routes
// that already use AnonymousRequestBodyLimit (512 KB) keep it. Stored as
// matcha_api_body_limit.<field>; change with PUT /api/option/. 0 = no limit
// for that class.
type MatchaAPIBodyLimitSetting struct {
	// UserKB applies to signed-in users and to anonymous /api routes.
	UserKB int `json:"user_kb"`
	// AdminKB applies to administrators and the root user (options, channel
	// import, plugins and other legitimately large bodies).
	AdminKB int `json:"admin_kb"`
}

var matchaAPIBodyLimitSetting = MatchaAPIBodyLimitSetting{UserKB: 1024, AdminKB: 16 * 1024}

func init() {
	config.GlobalConfig.Register("matcha_api_body_limit", &matchaAPIBodyLimitSetting)
}

// GetMatchaAPIBodyLimitSetting returns a copy of the current options.
func GetMatchaAPIBodyLimitSetting() MatchaAPIBodyLimitSetting {
	return matchaAPIBodyLimitSetting
}
