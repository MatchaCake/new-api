package operation_setting

import "github.com/QuantumNous/new-api/setting/config"

// Fork (抹茶公益站): how many model requests one account may have in progress
// at the same time. Stored as matcha_concurrency.<field>; change with
// PUT /api/option/.
type MatchaConcurrencySetting struct {
	// MaxInFlightPerUser counts every model request of the account, whatever
	// API key or IP it comes from. 0 (or less) means unlimited.
	MaxInFlightPerUser int `json:"max_in_flight_per_user"`
}

var matchaConcurrencySetting = MatchaConcurrencySetting{MaxInFlightPerUser: 5}

func init() {
	config.GlobalConfig.Register("matcha_concurrency", &matchaConcurrencySetting)
}

// GetMatchaConcurrencySetting returns a copy of the current options.
func GetMatchaConcurrencySetting() MatchaConcurrencySetting {
	return matchaConcurrencySetting
}
