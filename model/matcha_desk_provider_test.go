package model

import (
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Exercise the production settlement entry points so a lost upstream hook on
// a single provider cannot be hidden by testing the common eligibility helper.
func TestMatchaDeskProviderSettlements(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	for _, tc := range []struct {
		provider string
		settle   func(string) error
	}{
		{PaymentProviderStripe, func(trade string) error { return Recharge(trade, "", "", 2) }},
		{PaymentProviderCreem, func(trade string) error { return RechargeCreem(trade, "", "", "", 2) }},
		{PaymentProviderWaffo, func(trade string) error { return RechargeWaffo(trade, "", 2) }},
		{PaymentProviderWaffoPancake, func(trade string) error { return RechargeWaffoPancake(trade, 2) }},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			u := newMatchaDeskPaidUser(t, common.RoleCommonUser)
			order := TopUp{UserId: u.Id, TradeNo: "desk-" + tc.provider, Money: 2, Amount: 2,
				PaymentMethod: tc.provider, PaymentProvider: tc.provider, Status: common.TopUpStatusPending}
			require.NoError(t, DB.Create(&order).Error)
			require.NoError(t, tc.settle(order.TradeNo))
			paid, err := MatchaDeskEverPaid(u.Id)
			require.NoError(t, err)
			require.True(t, paid)
		})
	}
}

func TestMatchaDeskSubscriptionPaymentSource(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	// The upstream subscription transaction reads the database clock through
	// its own connection. Use an isolated database with a real connection pool.
	previous, previousLogs := DB, LOG_DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "subscription.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	DB, LOG_DB = db, db
	t.Cleanup(func() { DB, LOG_DB = previous, previousLogs; _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}, &SubscriptionPlan{}, &SubscriptionOrder{}, &UserSubscription{}, &Log{}))
	require.NoError(t, PrepareMatchaDeskPaidSchema())
	plan := insertSubscriptionPlanForPaymentGuardTest(t, 76201)
	InvalidateSubscriptionPlanCache(plan.Id)
	t.Cleanup(func() { InvalidateSubscriptionPlanCache(plan.Id) })
	buyer := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	order := SubscriptionOrder{UserId: buyer.Id, PlanId: plan.Id, TradeNo: "desk-subscription-external",
		Money: plan.PriceAmount, PaymentProvider: PaymentProviderStripe, PaymentMethod: PaymentMethodStripe, Status: common.TopUpStatusPending}
	require.NoError(t, DB.Create(&order).Error)
	require.NoError(t, CompleteSubscriptionOrder(order.TradeNo, "", PaymentProviderStripe, PaymentMethodStripe, plan.PriceAmount))
	paid, err := MatchaDeskEverPaid(buyer.Id)
	require.NoError(t, err)
	require.True(t, paid)

	wallet := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	require.NoError(t, DB.Model(wallet).Update("quota", 10000000).Error)
	require.NoError(t, PurchaseSubscriptionWithBalance(wallet.Id, plan.Id))
	paid, err = MatchaDeskEverPaid(wallet.Id)
	require.NoError(t, err)
	require.False(t, paid)
}

func TestMatchaDeskBackfillSkipsTestModeSubscriptions(t *testing.T) {
	for _, tc := range []struct {
		name, provider, payload string
		sandbox                 bool
	}{
		{"stripe receipt without a mode", PaymentProviderStripe, `{"customer":"local","currency":"USD","amount_total":"275","event_type":"checkout.session.completed"}`, false},
		{"stripe live", PaymentProviderStripe, `{"livemode":true,"amount_total":275}`, false},
		{"stripe test", PaymentProviderStripe, `{"livemode":false,"amount_total":275}`, true},
		{"creem test order", PaymentProviderCreem, `{"object":{"order":{"mode":"test"}}}`, true},
		{"creem test event", PaymentProviderCreem, `{"object":{"mode":"test","order":{"mode":"prod"}}}`, true},
		{"creem live", PaymentProviderCreem, `{"object":{"order":{"mode":"prod"}}}`, false},
		{"pancake test", PaymentProviderWaffoPancake, `{"mode":"test"}`, true},
		{"pancake live", PaymentProviderWaffoPancake, `{"mode":"prod"}`, false},
		{"epay", PaymentProviderEpay, `{"VerifyStatus":true}`, false},
		{"unreadable payload", PaymentProviderStripe, `not json`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.sandbox, matchaDeskSandboxSubscription(&SubscriptionOrder{PaymentProvider: tc.provider, ProviderPayload: tc.payload}))
		})
	}
}
