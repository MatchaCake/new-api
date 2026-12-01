package operation_setting

import (
	"testing"

	"github.com/QuantumNous/new-api/setting/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchaTrialPackDefaultsAreOff(t *testing.T) {
	s := GetMatchaTrialPackSetting()
	assert.False(t, s.Enabled)
	assert.Equal(t, 1, s.PayAmount)
	assert.Equal(t, 2, s.CreditAmount)
	assert.Equal(t, 30, s.DailyLimit)
	assert.False(t, s.Active(), "off by default")

	exported, err := config.ConfigToMap(config.GlobalConfig.Get("matcha_trial_pack"))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"enabled": "false", "pay_amount": "1", "credit_amount": "2", "daily_limit": "30"}, exported)
}

func TestMatchaTrialPackInvalidConfigCountsAsOff(t *testing.T) {
	valid := MatchaTrialPackSetting{Enabled: true, PayAmount: 1, CreditAmount: 2, DailyLimit: 30}
	assert.True(t, valid.Active())
	assert.Equal(t, 1, valid.BonusAmount())
	for name, s := range map[string]MatchaTrialPackSetting{
		"switched off":          {Enabled: false, PayAmount: 1, CreditAmount: 2},
		"pays nothing":          {Enabled: true, PayAmount: 0, CreditAmount: 2},
		"credits less than pay": {Enabled: true, PayAmount: 2, CreditAmount: 1},
		"no bonus":              {Enabled: true, PayAmount: 2, CreditAmount: 2},
		"credit too large":      {Enabled: true, PayAmount: 1, CreditAmount: matchaTrialPackMaxAmount + 1},
		"negative daily limit":  {Enabled: true, PayAmount: 1, CreditAmount: 2, DailyLimit: -1},
	} {
		assert.False(t, s.Active(), name)
	}
}
