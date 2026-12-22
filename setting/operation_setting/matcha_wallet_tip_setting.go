package operation_setting

import (
	"regexp"
	"strconv"

	"github.com/QuantumNous/new-api/setting/config"
)

// Fork (抹茶公益站): tips from one account's balance to the author of a public
// desk pet (docs/matcha/wallet-tip.md). Options are stored as
// matcha_wallet_tip.<field> and changed with PUT /api/option/.
//
// Every field is kept as text and parsed when used: the config loader leaves
// a number it cannot parse at its previous value, and here a value that is not
// a plain number must switch tipping off instead.

// MatchaWalletTipSetting holds the options as stored.
type MatchaWalletTipSetting struct {
	Enabled string `json:"enabled"`
	// MinCents and MaxCents bound one tip, in US cents of quota.
	MinCents string `json:"min_cents"`
	MaxCents string `json:"max_cents"`
	// DailyUSD and MonthlyUSD cap what one account sends per UTC+8 day and in
	// any 30 days; PayeeDailyUSD caps what one author receives per day.
	DailyUSD      string `json:"daily_usd"`
	MonthlyUSD    string `json:"monthly_usd"`
	PayeeDailyUSD string `json:"payee_daily_usd"`
	// PaidHoldHours is how long after payment a top-up starts to count.
	PaidHoldHours string `json:"paid_hold_hours"`
}

// MatchaWalletTipLimits are the parsed limits.
type MatchaWalletTipLimits struct {
	MinCents, MaxCents                  int
	DailyUSD, MonthlyUSD, PayeeDailyUSD int
	PaidHoldHours                       int
}

// MatchaWalletTipHardLimits bound the options, so a typo cannot open a large
// hole: $50 per tip and $100 per day whatever the options say.
var MatchaWalletTipHardLimits = MatchaWalletTipLimits{
	MinCents: 1, MaxCents: 5000, DailyUSD: 100, MonthlyUSD: 3000, PayeeDailyUSD: 100, PaidHoldHours: 720,
}

var matchaWalletTipSetting = MatchaWalletTipSetting{
	Enabled:  "false",
	MinCents: "10", MaxCents: "500",
	DailyUSD: "10", MonthlyUSD: "50", PayeeDailyUSD: "50",
	PaidHoldHours: "72",
}

func init() {
	config.GlobalConfig.Register("matcha_wallet_tip", &matchaWalletTipSetting)
}

// GetMatchaWalletTipSetting returns a copy of the current options.
func GetMatchaWalletTipSetting() MatchaWalletTipSetting {
	return matchaWalletTipSetting
}

var matchaWalletTipNumber = regexp.MustCompile(`^[0-9]{1,5}$`)

// Limits returns the parsed limits and whether every one of them is usable.
func (s MatchaWalletTipSetting) Limits() (MatchaWalletTipLimits, bool) {
	hard := MatchaWalletTipHardLimits
	var limits MatchaWalletTipLimits
	for _, field := range []struct {
		text     string
		min, max int
		value    *int
	}{
		{s.MinCents, hard.MinCents, hard.MaxCents, &limits.MinCents},
		{s.MaxCents, hard.MinCents, hard.MaxCents, &limits.MaxCents},
		{s.DailyUSD, 1, hard.DailyUSD, &limits.DailyUSD},
		{s.MonthlyUSD, 1, hard.MonthlyUSD, &limits.MonthlyUSD},
		{s.PayeeDailyUSD, 1, hard.PayeeDailyUSD, &limits.PayeeDailyUSD},
		{s.PaidHoldHours, 0, hard.PaidHoldHours, &limits.PaidHoldHours},
	} {
		if !matchaWalletTipNumber.MatchString(field.text) {
			return MatchaWalletTipLimits{}, false
		}
		value, err := strconv.Atoi(field.text)
		if err != nil || value < field.min || value > field.max {
			return MatchaWalletTipLimits{}, false
		}
		*field.value = value
	}
	if limits.MinCents > limits.MaxCents {
		return MatchaWalletTipLimits{}, false
	}
	return limits, true
}

// ActiveLimits returns the limits when tipping is switched on with a usable
// configuration. Anything else counts as switched off.
func (s MatchaWalletTipSetting) ActiveLimits() (MatchaWalletTipLimits, bool) {
	limits, ok := s.Limits()
	if !ok || s.Enabled != "true" {
		return MatchaWalletTipLimits{}, false
	}
	return limits, true
}
