package operation_setting

import "github.com/QuantumNous/new-api/setting/config"

// Fork (抹茶公益站): first-payment trial pack. An account that has never paid
// buys PayAmount USD of quota once and receives CreditAmount USD. Options are
// stored as matcha_trial_pack.<field> and can be changed with PUT /api/option/.

// MatchaTrialPackSetting holds the trial pack options. Amounts are whole USD
// quota units (one unit = common.QuotaPerUnit quota).
type MatchaTrialPackSetting struct {
	Enabled      bool `json:"enabled"`
	PayAmount    int  `json:"pay_amount"`
	CreditAmount int  `json:"credit_amount"`
	// DailyLimit caps how many accounts per day (Asia/Shanghai) can hold or
	// receive a trial pack. 0 means unlimited.
	DailyLimit int `json:"daily_limit"`
}

// matchaTrialPackMaxAmount bounds the amounts so a typo cannot hand out a
// large grant.
const matchaTrialPackMaxAmount = 100

var matchaTrialPackSetting = MatchaTrialPackSetting{
	Enabled:      false,
	PayAmount:    1,
	CreditAmount: 2,
	DailyLimit:   30,
}

func init() {
	config.GlobalConfig.Register("matcha_trial_pack", &matchaTrialPackSetting)
}

// GetMatchaTrialPackSetting returns a copy of the current options.
func GetMatchaTrialPackSetting() MatchaTrialPackSetting {
	return matchaTrialPackSetting
}

// Active reports whether the trial pack is switched on with a usable
// configuration (a positive bonus). An invalid configuration counts as
// switched off.
func (s MatchaTrialPackSetting) Active() bool {
	return s.Enabled &&
		s.PayAmount >= 1 &&
		s.CreditAmount > s.PayAmount &&
		s.CreditAmount <= matchaTrialPackMaxAmount &&
		s.DailyLimit >= 0
}

// BonusAmount is the extra USD credited on top of what was paid.
func (s MatchaTrialPackSetting) BonusAmount() int {
	return s.CreditAmount - s.PayAmount
}
