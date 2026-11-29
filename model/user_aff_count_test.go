package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The inviter's aff_count must track how many users carry their inviter_id,
// even when the site pays no sign-up reward to the inviter.

func setAffCountTestGlobals(t *testing.T, quotaForInviter int, complianceConfirmed bool) {
	t.Helper()
	oldInviter, oldInvitee, oldNewUser := common.QuotaForInviter, common.QuotaForInvitee, common.QuotaForNewUser
	ps := operation_setting.GetPaymentSetting()
	oldConfirmed, oldVersion := ps.ComplianceConfirmed, ps.ComplianceTermsVersion
	common.QuotaForInviter = quotaForInviter
	common.QuotaForInvitee = 0
	common.QuotaForNewUser = 0
	ps.ComplianceConfirmed = complianceConfirmed
	ps.ComplianceTermsVersion = operation_setting.CurrentComplianceTermsVersion
	t.Cleanup(func() {
		common.QuotaForInviter, common.QuotaForInvitee, common.QuotaForNewUser = oldInviter, oldInvitee, oldNewUser
		ps.ComplianceConfirmed, ps.ComplianceTermsVersion = oldConfirmed, oldVersion
	})
}

func getAffCountTestUser(t *testing.T, id int) User {
	t.Helper()
	var user User
	require.NoError(t, DB.Select("id", "aff_count", "aff_quota", "aff_history").Where("id = ?", id).First(&user).Error)
	return user
}

func countInviterBonusLogs(t *testing.T, userId int) int64 {
	t.Helper()
	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).
		Where("user_id = ? AND type = ? AND content LIKE ?", userId, LogTypeSystem, "Bonus for inviting a user%").
		Count(&count).Error)
	return count
}

func TestRegisterWithInviterCountsInviteeWithoutReward(t *testing.T) {
	truncateTables(t)
	setAffCountTestGlobals(t, 0, true)
	insertAffRebateTestUser(t, 701, "affcnt_a", 0)

	invitee := User{Username: "affcnt_b", Password: "password123", InviterId: 701}
	require.NoError(t, invitee.Insert(701))

	a := getAffCountTestUser(t, 701)
	assert.Equal(t, 1, a.AffCount)
	assert.Equal(t, 0, a.AffQuota)
	assert.Equal(t, 0, a.AffHistoryQuota)
	assert.Equal(t, int64(0), countInviterBonusLogs(t, 701), "no bonus log when the inviter reward is 0")
}

func TestRegisterWithInviterCountsInviteeWithoutPaymentCompliance(t *testing.T) {
	truncateTables(t)
	// inviter_id is stored whether or not payment compliance is confirmed, so
	// the count follows it; the reward still needs compliance.
	setAffCountTestGlobals(t, 1000, false)
	insertAffRebateTestUser(t, 711, "affcnt_c", 0)

	invitee := User{Username: "affcnt_d", Password: "password123", InviterId: 711}
	require.NoError(t, invitee.Insert(711))

	a := getAffCountTestUser(t, 711)
	assert.Equal(t, 1, a.AffCount)
	assert.Equal(t, 0, a.AffQuota)
	assert.Equal(t, int64(0), countInviterBonusLogs(t, 711))
}

func TestRegisterWithInviterRewardCountsOnce(t *testing.T) {
	truncateTables(t)
	setAffCountTestGlobals(t, 1000, true)
	insertAffRebateTestUser(t, 721, "affcnt_e", 0)

	invitee := User{Username: "affcnt_f", Password: "password123", InviterId: 721}
	require.NoError(t, invitee.Insert(721))

	a := getAffCountTestUser(t, 721)
	assert.Equal(t, 1, a.AffCount, "a paid reward must not count the invitee twice")
	assert.Equal(t, 1000, a.AffQuota)
	assert.Equal(t, 1000, a.AffHistoryQuota)
	assert.Equal(t, int64(1), countInviterBonusLogs(t, 721))
}

func TestOAuthRegisterWithInviterCountsInviteeWithoutReward(t *testing.T) {
	truncateTables(t)
	setAffCountTestGlobals(t, 0, true)
	insertAffRebateTestUser(t, 731, "affcnt_g", 0)

	invitee := User{Username: "affcnt_h", InviterId: 731, Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
	require.NoError(t, invitee.InsertWithTx(DB, 731))
	invitee.FinalizeOAuthUserCreation(731)

	a := getAffCountTestUser(t, 731)
	assert.Equal(t, 1, a.AffCount)
	assert.Equal(t, 0, a.AffQuota)
	assert.Equal(t, 0, a.AffHistoryQuota)
	assert.Equal(t, int64(0), countInviterBonusLogs(t, 731))
}

func TestRegisterWithoutInviterLeavesCountsAlone(t *testing.T) {
	truncateTables(t)
	setAffCountTestGlobals(t, 0, true)
	insertAffRebateTestUser(t, 741, "affcnt_i", 0)

	invitee := User{Username: "affcnt_j", Password: "password123"}
	require.NoError(t, invitee.Insert(0))

	assert.Equal(t, 0, getAffCountTestUser(t, 741).AffCount)
}
