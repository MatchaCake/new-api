package operation_setting

import (
	"testing"

	"github.com/QuantumNous/new-api/setting/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchaWalletTipDefaultsAreOffWithTheAgreedLimits(t *testing.T) {
	setting := GetMatchaWalletTipSetting()
	_, on := setting.ActiveLimits()
	assert.False(t, on, "off until switched on")
	limits, ok := setting.Limits()
	require.True(t, ok)
	assert.Equal(t, MatchaWalletTipLimits{MinCents: 10, MaxCents: 500, DailyUSD: 10, MonthlyUSD: 50, PayeeDailyUSD: 50, PaidHoldHours: 72}, limits)
}

// Options pass through the site's own option loader. One unusable value
// switches tipping off; none is replaced by an earlier or default value.
func TestMatchaWalletTipUnusableOptionsSwitchItOff(t *testing.T) {
	old := GetMatchaWalletTipSetting()
	t.Cleanup(func() { matchaWalletTipSetting = old })
	good := map[string]string{"enabled": "true", "min_cents": "10", "max_cents": "500", "daily_usd": "2", "monthly_usd": "50", "payee_daily_usd": "50", "paid_hold_hours": "72"}
	load := func(changes map[string]string) (MatchaWalletTipLimits, bool) {
		values := map[string]string{}
		for _, source := range []map[string]string{good, changes} {
			for key, value := range source {
				values["matcha_wallet_tip."+key] = value
			}
		}
		require.NoError(t, config.GlobalConfig.LoadFromDB(values))
		return GetMatchaWalletTipSetting().ActiveLimits()
	}
	limits, on := load(nil)
	require.True(t, on)
	assert.Equal(t, 2, limits.DailyUSD)
	for key, values := range map[string][]string{
		"enabled":         {"false", "", "1", "True", "yes"},
		"min_cents":       {"0", "-1", "", "abc", "0.1", "501", "1e1", " 10", "+10"},
		"max_cents":       {"0", "9", "5001", "99999999999999999999", "null"},
		"daily_usd":       {"0", "101", "-5", "10.0"},
		"monthly_usd":     {"0", "3001", "x"},
		"payee_daily_usd": {"0", "101"},
		"paid_hold_hours": {"-1", "721", "", "72h"},
	} {
		for _, value := range values {
			_, on := load(map[string]string{key: value})
			assert.False(t, on, "%s=%q", key, value)
		}
	}
	for _, edge := range []map[string]string{{"min_cents": "500"}, {"max_cents": "5000"}, {"paid_hold_hours": "0"}, {"daily_usd": "100"}} {
		_, on := load(edge)
		assert.True(t, on, "%v", edge)
	}
}
