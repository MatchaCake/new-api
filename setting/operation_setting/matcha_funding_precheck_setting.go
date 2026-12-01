package operation_setting

import "github.com/QuantumNous/new-api/setting/config"

// Fork (抹茶公益站): reject a model request from an account that has nothing to
// pay with before the request body is read. Stored as
// matcha_funding_precheck.<field>; change with PUT /api/option/.
type MatchaFundingPrecheckSetting struct {
	Enabled bool `json:"enabled"`
}

var matchaFundingPrecheckSetting = MatchaFundingPrecheckSetting{Enabled: true}

func init() {
	config.GlobalConfig.Register("matcha_funding_precheck", &matchaFundingPrecheckSetting)
}

// GetMatchaFundingPrecheckSetting returns a copy of the current options.
func GetMatchaFundingPrecheckSetting() MatchaFundingPrecheckSetting {
	return matchaFundingPrecheckSetting
}
