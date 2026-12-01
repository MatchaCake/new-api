package model

import (
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fork tests for the first-payment trial pack (matcha_trial_pack.go).
// Site-like numbers: Price 7 CNY per USD, QuotaPerUnit 500000, pay $1 get $2.

const trialTestUSD = 500000

func setTrialPackOptions(t *testing.T, values map[string]string) {
	t.Helper()
	cfg := config.GlobalConfig.Get("matcha_trial_pack")
	require.NotNil(t, cfg, "matcha_trial_pack must be registered as an option group")
	require.NoError(t, config.UpdateConfigFromMap(cfg, values))
}

func setupTrialPackModelTest(t *testing.T) {
	t.Helper()
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&MatchaTrialPackOrder{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM matcha_trial_pack_orders") })

	setAffRebateTestGlobals(t, 10)
	oldPrice := operation_setting.Price
	operation_setting.Price = 7
	t.Cleanup(func() { operation_setting.Price = oldPrice })

	old := operation_setting.GetMatchaTrialPackSetting()
	t.Cleanup(func() {
		setTrialPackOptions(t, map[string]string{
			"enabled":       strconv.FormatBool(old.Enabled),
			"pay_amount":    strconv.Itoa(old.PayAmount),
			"credit_amount": strconv.Itoa(old.CreditAmount),
			"daily_limit":   strconv.Itoa(old.DailyLimit),
		})
	})
	setTrialPackOptions(t, map[string]string{"enabled": "true", "pay_amount": "1", "credit_amount": "2", "daily_limit": "30"})
}

// newTrialOrder creates a trial-pack order the way the controller does.
func newTrialOrder(t *testing.T, userId int, tradeNo string) (*TopUp, error) {
	t.Helper()
	topUp := &TopUp{
		UserId: userId, Amount: 1, Money: 7, TradeNo: tradeNo, PaymentMethod: "alipay",
		PaymentProvider: PaymentProviderEpay, CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}
	s := operation_setting.GetMatchaTrialPackSetting()
	return topUp, CreateTrialPackOrder(topUp, trialTestUSD, s.DailyLimit)
}

func mustTrialOrder(t *testing.T, userId int, tradeNo string) *TopUp {
	t.Helper()
	topUp, err := newTrialOrder(t, userId, tradeNo)
	require.NoError(t, err)
	return topUp
}

func trialRow(t *testing.T, tradeNo string) MatchaTrialPackOrder {
	t.Helper()
	var row MatchaTrialPackOrder
	require.NoError(t, DB.Where("trade_no = ?", tradeNo).First(&row).Error)
	return row
}

func countTrialLogs(t *testing.T, userId int, pattern string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).
		Where("user_id = ? AND type = ? AND content LIKE ?", userId, LogTypeTopup, pattern).
		Count(&count).Error)
	return count
}

func backdateTrialOrder(t *testing.T, tradeNo string, seconds int64) {
	t.Helper()
	ts := common.GetTimestamp() - seconds
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Where("trade_no = ?", tradeNo).
		Updates(map[string]any{"created_at": ts, "reserved_at": ts}).Error)
}

func TestTrialPackGrantsBonusOnceAndRebatesOnlyThePaidPart(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 701, "trial_inviter", 0)
	insertAffRebateTestUser(t, 702, "trial_buyer", 701)

	order := mustTrialOrder(t, 702, "TRIALUSR702NOa")
	alreadyDone, err := RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.False(t, alreadyDone)

	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 702).Quota, "pay $1, get $2")
	row := trialRow(t, order.TradeNo)
	assert.Equal(t, TrialPackStatusGranted, row.Status)
	require.NotNil(t, row.GrantedUserId)
	assert.Equal(t, 702, *row.GrantedUserId)
	assert.Equal(t, trialTestUSD, row.BonusQuota)
	// Rebate: 10% of the $1 actually paid, not of the $2 credited.
	inviter := getAffRebateTestUser(t, 701)
	assert.Equal(t, trialTestUSD/10, inviter.AffQuota)
	assert.Equal(t, int64(1), countTrialLogs(t, 702, "%Trial pack bonus%"))
	assert.Equal(t, common.TopUpStatusSuccess, GetTopUpByTradeNo(order.TradeNo).Status)
	assert.Equal(t, int64(1), GetTopUpByTradeNo(order.TradeNo).Amount, "the TopUp row keeps the paid amount")

	// Replayed callback: no second credit, no second bonus, no second rebate.
	alreadyDone, err = RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.True(t, alreadyDone)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 702).Quota)
	assert.Equal(t, trialTestUSD/10, getAffRebateTestUser(t, 701).AffQuota)
	assert.Equal(t, int64(1), countTrialLogs(t, 702, "%Trial pack bonus%"))

	status, err := GetTrialPackStatus(702, 30)
	require.NoError(t, err)
	assert.False(t, status.Eligible)
	assert.Equal(t, TrialPackStatusReasonAlreadyPaid, status.Reason)
	assert.True(t, status.Claimed)

	_, err = newTrialOrder(t, 702, "TRIALUSR702NOb")
	assert.ErrorIs(t, err, ErrTrialPackNotEligible, "second order after the bonus is refused")
}

func TestTrialPackLaterOrdersOfTheSameAccountCreditOnlyWhatWasPaid(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 711, "trial_multi", 0)

	// Three orders opened while still eligible, all paid.
	orders := []*TopUp{
		mustTrialOrder(t, 711, "TRIALUSR711NO1"),
		mustTrialOrder(t, 711, "TRIALUSR711NO2"),
		mustTrialOrder(t, 711, "TRIALUSR711NO3"),
	}
	for _, order := range orders {
		_, err := RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
		require.NoError(t, err)
	}
	// $2 for the first, $1 for each later one: never more, never less than paid.
	assert.Equal(t, 4*trialTestUSD, getAffRebateTestUser(t, 711).Quota)
	assert.Equal(t, TrialPackStatusGranted, trialRow(t, orders[0].TradeNo).Status)
	for _, order := range orders[1:] {
		row := trialRow(t, order.TradeNo)
		assert.Equal(t, TrialPackStatusPaidOnly, row.Status)
		assert.Equal(t, TrialPackReasonAlreadyPaid, row.Reason)
		assert.Nil(t, row.GrantedUserId)
		assert.Equal(t, common.TopUpStatusSuccess, GetTopUpByTradeNo(order.TradeNo).Status)
	}
	assert.Equal(t, int64(2), countTrialLogs(t, 711, "%credited the paid amount only%"))
}

func TestTrialPackConcurrentCallbacksGrantOnce(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 721, "trial_race_inviter", 0)
	insertAffRebateTestUser(t, 722, "trial_race", 721)

	orders := []*TopUp{
		mustTrialOrder(t, 722, "TRIALUSR722NO1"),
		mustTrialOrder(t, 722, "TRIALUSR722NO2"),
	}
	// Each order's callback is delivered five times at once.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		for _, order := range orders {
			wg.Add(1)
			go func(tradeNo string) {
				defer wg.Done()
				_, err := RechargeEpay(tradeNo, "alipay", "127.0.0.1")
				assert.NoError(t, err)
			}(order.TradeNo)
		}
	}
	wg.Wait()

	assert.Equal(t, 3*trialTestUSD, getAffRebateTestUser(t, 722).Quota, "$1 + $1 paid, one $1 bonus")
	var granted int64
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Where("user_id = ? AND status = ?", 722, TrialPackStatusGranted).Count(&granted).Error)
	assert.Equal(t, int64(1), granted)
	assert.Equal(t, 2*(trialTestUSD/10), getAffRebateTestUser(t, 721).AffQuota, "rebate on the $2 paid, once per order")
}

func TestTrialPackUniqueIndexAllowsOneBonusPerAccount(t *testing.T) {
	setupTrialPackModelTest(t)
	uid := 731
	require.NoError(t, DB.Create(&MatchaTrialPackOrder{TradeNo: "U1", UserId: uid, GrantedUserId: &uid, Status: TrialPackStatusGranted}).Error)
	err := DB.Create(&MatchaTrialPackOrder{TradeNo: "U2", UserId: uid, GrantedUserId: &uid, Status: TrialPackStatusGranted}).Error
	assert.Error(t, err, "the database rejects a second granted row for the same account")
	// Rows without a grant do not collide.
	require.NoError(t, DB.Create(&MatchaTrialPackOrder{TradeNo: "U3", UserId: uid, Status: TrialPackStatusPaidOnly}).Error)
	require.NoError(t, DB.Create(&MatchaTrialPackOrder{TradeNo: "U4", UserId: uid, Status: TrialPackStatusPending}).Error)
}

func TestTrialPackEligibilityCountsOnlyRealPayments(t *testing.T) {
	setupTrialPackModelTest(t)

	// Paid online before (any provider, including admin-completed orders).
	insertAffRebateTestUser(t, 741, "paid_epay", 0)
	createEpayTestOrder(t, 741, "OLD-EPAY", PaymentProviderEpay, common.TopUpStatusSuccess)
	insertAffRebateTestUser(t, 742, "paid_stripe", 0)
	createEpayTestOrder(t, 742, "OLD-STRIPE", PaymentProviderStripe, common.TopUpStatusSuccess)
	// Bought a subscription with an external payment.
	insertAffRebateTestUser(t, 743, "paid_sub", 0)
	require.NoError(t, DB.Create(&SubscriptionOrder{UserId: 743, PlanId: 1, Money: 10, TradeNo: "SUBUSR743", PaymentMethod: "alipay",
		PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusSuccess}).Error)
	for _, id := range []int{741, 742, 743} {
		status, err := GetTrialPackStatus(id, 30)
		require.NoError(t, err)
		assert.False(t, status.Eligible, "user %d", id)
		assert.Equal(t, TrialPackStatusReasonAlreadyPaid, status.Reason)
		_, err = newTrialOrder(t, id, fmt.Sprintf("TRIALUSR%dNO", id))
		assert.ErrorIs(t, err, ErrTrialPackNotEligible, "user %d", id)
	}

	// Free quota only: redemption code, admin adjustment, check-in, invitation
	// rewards all change users.quota without a paid order; a subscription
	// bought from that balance is not a new payment; unpaid or failed orders
	// do not count either.
	insertAffRebateTestUser(t, 744, "free_quota", 0)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 744).Update("quota", 5*trialTestUSD).Error)
	require.NoError(t, DB.Create(&SubscriptionOrder{UserId: 744, PlanId: 1, Money: 1, TradeNo: "SUBBALUSR744", PaymentMethod: PaymentMethodBalance,
		PaymentProvider: PaymentProviderBalance, Status: common.TopUpStatusSuccess}).Error)
	createEpayTestOrder(t, 744, "UNPAID-744", PaymentProviderEpay, common.TopUpStatusPending)
	createEpayTestOrder(t, 744, "FAILED-744", PaymentProviderEpay, common.TopUpStatusFailed)
	status, err := GetTrialPackStatus(744, 30)
	require.NoError(t, err)
	assert.True(t, status.Eligible)
	assert.Empty(t, status.Reason)
	assert.False(t, status.Claimed)
	mustTrialOrder(t, 744, "TRIALUSR744NO")
}

func TestTrialPackPaidOnlyWhenAnotherTopUpSucceededFirst(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 751, "trial_then_normal", 0)

	trial := mustTrialOrder(t, 751, "TRIALUSR751NO")
	normal := createEpayTestOrder(t, 751, "USR751NOnormal", PaymentProviderEpay, common.TopUpStatusPending) // $2 for 10
	_, err := RechargeEpay(normal.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	_, err = RechargeEpay(trial.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)

	assert.Equal(t, 3*trialTestUSD, getAffRebateTestUser(t, 751).Quota, "$2 normal + $1 trial paid, no bonus")
	row := trialRow(t, trial.TradeNo)
	assert.Equal(t, TrialPackStatusPaidOnly, row.Status)
	assert.Equal(t, TrialPackReasonAlreadyPaid, row.Reason)
}

func TestTrialPackSwitchedOffBeforePaymentCreditsPaidAmount(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 761, "trial_off", 0)

	order := mustTrialOrder(t, 761, "TRIALUSR761NO")
	setTrialPackOptions(t, map[string]string{"enabled": "false"})
	_, err := RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, trialTestUSD, getAffRebateTestUser(t, 761).Quota, "paid $1, got $1")
	row := trialRow(t, order.TradeNo)
	assert.Equal(t, TrialPackStatusPaidOnly, row.Status)
	assert.Equal(t, TrialPackReasonDisabled, row.Reason)

	// An invalid configuration counts as switched off.
	insertAffRebateTestUser(t, 762, "trial_bad_cfg", 0)
	setTrialPackOptions(t, map[string]string{"enabled": "true"})
	order = mustTrialOrder(t, 762, "TRIALUSR762NO")
	setTrialPackOptions(t, map[string]string{"credit_amount": "0"})
	assert.False(t, operation_setting.GetMatchaTrialPackSetting().Active())
	_, err = RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, trialTestUSD, getAffRebateTestUser(t, 762).Quota)
}

func TestTrialPackBonusNeverExceedsQuotedOrCurrentSetting(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 771, "trial_raised", 0)
	insertAffRebateTestUser(t, 772, "trial_lowered", 0)

	raised := mustTrialOrder(t, 771, "TRIALUSR771NO")
	lowered := mustTrialOrder(t, 772, "TRIALUSR772NO")

	// Raised after ordering: the order keeps the $1 bonus it was quoted.
	setTrialPackOptions(t, map[string]string{"credit_amount": "5"})
	_, err := RechargeEpay(raised.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 771).Quota)

	// Quoted a $3 bonus, lowered to $1 before payment: only the current $1.
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Where("trade_no = ?", lowered.TradeNo).
		Update("bonus_quota", 3*trialTestUSD).Error)
	setTrialPackOptions(t, map[string]string{"credit_amount": "2"})
	_, err = RechargeEpay(lowered.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 772).Quota)
	assert.Equal(t, trialTestUSD, trialRow(t, lowered.TradeNo).BonusQuota)

	// Lowered to no bonus at all: the setting is inactive, only what was paid.
	insertAffRebateTestUser(t, 773, "trial_no_bonus", 0)
	none := mustTrialOrder(t, 773, "TRIALUSR773NO")
	setTrialPackOptions(t, map[string]string{"credit_amount": "1"})
	_, err = RechargeEpay(none.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, trialTestUSD, getAffRebateTestUser(t, 773).Quota)
	assert.Equal(t, TrialPackStatusPaidOnly, trialRow(t, none.TradeNo).Status)
}

func TestTrialPackDailyLimitReservesSlotsAtOrderTime(t *testing.T) {
	setupTrialPackModelTest(t)
	setTrialPackOptions(t, map[string]string{"daily_limit": "2"})
	for id := 781; id <= 784; id++ {
		insertAffRebateTestUser(t, id, fmt.Sprintf("trial_cap_%d", id), 0)
	}

	a := mustTrialOrder(t, 781, "TRIALUSR781NO1")
	mustTrialOrder(t, 782, "TRIALUSR782NO1")
	_, err := newTrialOrder(t, 783, "TRIALUSR783NO1")
	assert.ErrorIs(t, err, ErrTrialPackSoldOut)
	status, err := GetTrialPackStatus(783, 2)
	require.NoError(t, err)
	assert.False(t, status.Eligible)
	assert.Equal(t, TrialPackStatusReasonSoldOut, status.Reason)

	// An account already holding a slot may open another order; it still
	// counts once.
	mustTrialOrder(t, 781, "TRIALUSR781NO2")
	status, err = GetTrialPackStatus(781, 2)
	require.NoError(t, err)
	assert.True(t, status.Eligible)

	// Paid within the window: granted even though the day is full.
	_, err = RechargeEpay(a.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 781).Quota)

	// 782's unpaid reservation lapses and frees its slot; 781's grant keeps its.
	backdateTrialOrder(t, "TRIALUSR782NO1", TrialPackReservationSeconds+60)
	mustTrialOrder(t, 783, "TRIALUSR783NO2")
	_, err = newTrialOrder(t, 784, "TRIALUSR784NO1")
	assert.ErrorIs(t, err, ErrTrialPackSoldOut)

	// Unlimited.
	setTrialPackOptions(t, map[string]string{"daily_limit": "0"})
	mustTrialOrder(t, 784, "TRIALUSR784NO2")
}

func TestTrialPackLatePaymentTakesASlotOnlyIfOneIsLeft(t *testing.T) {
	setupTrialPackModelTest(t)
	setTrialPackOptions(t, map[string]string{"daily_limit": "1"})
	for id := 791; id <= 793; id++ {
		insertAffRebateTestUser(t, id, fmt.Sprintf("trial_late_%d", id), 0)
	}

	// 791 orders, lets the reservation lapse, and 792 takes the slot.
	late := mustTrialOrder(t, 791, "TRIALUSR791NO")
	backdateTrialOrder(t, late.TradeNo, TrialPackReservationSeconds+60)
	onTime := mustTrialOrder(t, 792, "TRIALUSR792NO")

	_, err := RechargeEpay(late.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, trialTestUSD, getAffRebateTestUser(t, 791).Quota, "late and sold out: only what was paid")
	row := trialRow(t, late.TradeNo)
	assert.Equal(t, TrialPackStatusPaidOnly, row.Status)
	assert.Equal(t, TrialPackReasonSoldOut, row.Reason)

	_, err = RechargeEpay(onTime.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 792).Quota)

	// Late with a slot left: granted, counted on the settlement day.
	setTrialPackOptions(t, map[string]string{"daily_limit": "2"})
	late = mustTrialOrder(t, 793, "TRIALUSR793NO")
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Where("trade_no = ?", late.TradeNo).
		Updates(map[string]any{"created_at": common.GetTimestamp() - 2*86400, "reserved_at": common.GetTimestamp() - 2*86400, "day": "2000-01-01"}).Error)
	_, err = RechargeEpay(late.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 793).Quota)
	assert.Equal(t, trialPackDay(common.GetTimestamp()), trialRow(t, late.TradeNo).Day)
}

func TestTrialPackBonusThatWouldOverflowTheWalletIsWithheldNotFatal(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 851, "trial_full_wallet", 0)
	order := mustTrialOrder(t, 851, "TRIALUSR851NO")
	// Room for the paid $1 but not for the $1 bonus on top of it.
	start := common.MaxWalletQuota - trialTestUSD - trialTestUSD/2
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 851).Update("quota", start).Error)

	_, err := RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err, "the paid credit must not be rolled back because of the bonus")
	assert.Equal(t, start+trialTestUSD, getAffRebateTestUser(t, 851).Quota)
	assert.Equal(t, common.TopUpStatusSuccess, GetTopUpByTradeNo(order.TradeNo).Status)
	row := trialRow(t, order.TradeNo)
	assert.Equal(t, TrialPackStatusPaidOnly, row.Status)
	assert.Equal(t, TrialPackReasonWalletLimit, row.Reason)
}

func TestTrialPackAdminCompletionFollowsTheSameRules(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 801, "trial_admin", 0)

	first := mustTrialOrder(t, 801, "TRIALUSR801NO1")
	second := mustTrialOrder(t, 801, "TRIALUSR801NO2")
	require.NoError(t, ManualCompleteTopUp(first.TradeNo, "127.0.0.1"))
	require.NoError(t, ManualCompleteTopUp(first.TradeNo, "127.0.0.1"), "idempotent")
	require.NoError(t, ManualCompleteTopUp(second.TradeNo, "127.0.0.1"))
	assert.Equal(t, 3*trialTestUSD, getAffRebateTestUser(t, 801).Quota)
	assert.Equal(t, TrialPackStatusGranted, trialRow(t, first.TradeNo).Status)
	assert.Equal(t, TrialPackStatusPaidOnly, trialRow(t, second.TradeNo).Status)
}

func TestTrialPackLeavesOrdinaryOrdersUnchanged(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 811, "plain_on", 0)
	insertAffRebateTestUser(t, 812, "plain_off", 0)

	// A normal $1 order (same price as the trial pack) never gets the bonus.
	on := createEpayTestOrder(t, 811, "USR811NOplain", PaymentProviderEpay, common.TopUpStatusPending)
	_, err := RechargeEpay(on.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	setTrialPackOptions(t, map[string]string{"enabled": "false"})
	off := createEpayTestOrder(t, 812, "USR812NOplain", PaymentProviderEpay, common.TopUpStatusPending)
	_, err = RechargeEpay(off.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)

	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 811).Quota)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 812).Quota)
	var rows int64
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Count(&rows).Error)
	assert.Zero(t, rows)
	assert.Zero(t, countTrialLogs(t, 811, "%Trial pack%"))

	// Ordinary orders never read the new table: they settle even where it was
	// not migrated (only the master node migrates).
	require.NoError(t, DB.Migrator().DropTable(&MatchaTrialPackOrder{}))
	t.Cleanup(func() { require.NoError(t, DB.AutoMigrate(&MatchaTrialPackOrder{})) })
	insertAffRebateTestUser(t, 813, "plain_no_table", 0)
	plain := createEpayTestOrder(t, 813, "USR813NOplain", PaymentProviderEpay, common.TopUpStatusPending)
	_, err = RechargeEpay(plain.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, 2*trialTestUSD, getAffRebateTestUser(t, 813).Quota)
}

func TestTrialPackOrdersMustUseTheTrialTradeNumber(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 821, "trial_prefix", 0)
	for _, topUp := range []*TopUp{
		{UserId: 821, Amount: 1, Money: 7, TradeNo: "USR821NOx", PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusPending},
		{UserId: 821, Amount: 1, Money: 7, TradeNo: "TRIALUSR821NOx", PaymentProvider: PaymentProviderStripe, Status: common.TopUpStatusPending},
		{UserId: 821, Amount: 1, Money: 7, TradeNo: "TRIALUSR821NOy", PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusSuccess},
	} {
		assert.Error(t, CreateTrialPackOrder(topUp, trialTestUSD, 30), topUp.TradeNo)
	}
	var rows int64
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Count(&rows).Error)
	assert.Zero(t, rows)
}

func TestTrialPackUnpaidOrdersCannotKeepASlotAlive(t *testing.T) {
	setupTrialPackModelTest(t)
	setTrialPackOptions(t, map[string]string{"daily_limit": "1"})
	insertAffRebateTestUser(t, 831, "trial_hog", 0)
	insertAffRebateTestUser(t, 832, "trial_waiting", 0)

	// 831 holds the only slot and keeps opening orders 20 minutes apart.
	mustTrialOrder(t, 831, "TRIALUSR831NO1")
	backdateTrialOrder(t, "TRIALUSR831NO1", 20*60)
	second := mustTrialOrder(t, 831, "TRIALUSR831NO2")
	assert.Equal(t, trialRow(t, "TRIALUSR831NO1").ReservedAt, trialRow(t, second.TradeNo).ReservedAt,
		"a new order inherits the reservation instead of renewing it")
	_, err := newTrialOrder(t, 832, "TRIALUSR832NO1")
	assert.ErrorIs(t, err, ErrTrialPackSoldOut)

	// Thirty minutes after the first order the slot lapses for everyone.
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Where("user_id = ?", 831).
		Update("reserved_at", common.GetTimestamp()-TrialPackReservationSeconds-1).Error)
	mustTrialOrder(t, 832, "TRIALUSR832NO2")

	// 831 then pays its second order late: the day is full, so only what
	// was paid is credited.
	_, err = RechargeEpay(second.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, trialTestUSD, getAffRebateTestUser(t, 831).Quota)
}

func TestTrialPackCapsOrdersPerAccountPerDay(t *testing.T) {
	setupTrialPackModelTest(t)
	insertAffRebateTestUser(t, 841, "trial_spam", 0)
	for i := 0; i < TrialPackMaxOrdersPerDay; i++ {
		mustTrialOrder(t, 841, fmt.Sprintf("TRIALUSR841NO%d", i))
	}
	_, err := newTrialOrder(t, 841, "TRIALUSR841NOx")
	assert.ErrorIs(t, err, ErrTrialPackTooMany)
	status, err := GetTrialPackStatus(841, 30)
	require.NoError(t, err)
	assert.False(t, status.Eligible)
	assert.Equal(t, TrialPackStatusReasonTooMany, status.Reason)

	// Orders from an earlier day do not count.
	require.NoError(t, DB.Model(&MatchaTrialPackOrder{}).Where("user_id = ?", 841).
		Update("created_at", trialPackDayStart(common.GetTimestamp())-1).Error)
	mustTrialOrder(t, 841, "TRIALUSR841NOy")
}

func TestTrialPackDayUsesBeijingMidnight(t *testing.T) {
	assert.Equal(t, "2026-12-01", trialPackDay(time.Date(2026, 12, 1, 15, 59, 59, 0, time.UTC).Unix()))
	assert.Equal(t, "2026-12-02", trialPackDay(time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC).Unix()))
	assert.Equal(t, time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC).Unix(),
		trialPackDayStart(time.Date(2026, 12, 2, 15, 59, 59, 0, time.UTC).Unix()))
}
