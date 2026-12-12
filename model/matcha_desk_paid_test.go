package model

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupMatchaDeskPaidTest(t *testing.T) {
	t.Helper()
	truncateTables(t)
	require.NoError(t, PrepareMatchaDeskPaidSchema())
	for _, table := range []any{
		&MatchaDeskAdminAudit{}, &MatchaDeskPaidEvidence{}, &MatchaDeskPaidEligibility{}, &MatchaDeskTestAccount{},
	} {
		require.NoError(t, DB.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(table).Error)
	}
	_, signingKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "true")
	t.Setenv("MATCHA_DESK_TICKET_SEED", base64.RawURLEncoding.EncodeToString(signingKey.Seed()))
	oldQuotaPerUnit := common.QuotaPerUnit
	oldPrice := operation_setting.Price
	common.QuotaPerUnit = 500000
	operation_setting.Price = 7
	t.Cleanup(func() {
		common.QuotaPerUnit = oldQuotaPerUnit
		operation_setting.Price = oldPrice
	})
}

func newMatchaDeskPaidUser(t *testing.T, role int) *User {
	t.Helper()
	user := &User{
		Username: fmt.Sprintf("matcha-desk-paid-%s-%d", strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-")), time.Now().UnixNano()),
		Role:     role,
		Status:   common.UserStatusEnabled,
		Group:    "default",
		AffCode:  fmt.Sprintf("mdp-%d", time.Now().UnixNano()),
	}
	require.NoError(t, DB.Create(user).Error)
	return user
}

func insertMatchaDeskPaidLog(t *testing.T, userID int, createdAt int64, content, callbackProvider string) {
	t.Helper()
	other := ""
	if callbackProvider != "" {
		other = fmt.Sprintf(`{"admin_info":{"callback_payment_method":%q}}`, callbackProvider)
	}
	require.NoError(t, LOG_DB.Create(&Log{
		UserId: userID, Type: LogTypeTopup, CreatedAt: createdAt, Content: content, Other: other,
	}).Error)
}

func insertMatchaDeskPaidLogOther(t *testing.T, userID int, createdAt int64, content, other string) {
	t.Helper()
	require.NoError(t, LOG_DB.Create(&Log{
		UserId: userID, Type: LogTypeTopup, CreatedAt: createdAt, Content: content, Other: other,
	}).Error)
}

func TestMatchaDeskExternalTopUpMarksLifetimeQualification(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	user := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	order := &TopUp{
		UserId: user.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-EPAY-EXTERNAL",
		PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay,
		CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}
	require.NoError(t, DB.Create(order).Error)
	_, err := RechargeEpay(order.TradeNo, "alipay", "127.0.0.1", 10)
	require.NoError(t, err)
	paid, err := MatchaDeskEverPaid(user.Id)
	require.NoError(t, err)
	assert.True(t, paid)
	var evidence MatchaDeskPaidEvidence
	require.NoError(t, DB.Where("trade_no = ?", order.TradeNo).First(&evidence).Error)
	assert.Equal(t, MatchaDeskPaidSourceExternal, evidence.Source)
	assert.Equal(t, PaymentProviderEpay, evidence.PaymentProvider)
}

func TestMatchaDeskManualTopUpDoesNotQualify(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	user := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	order := &TopUp{
		UserId: user.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-MANUAL",
		PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay,
		CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}
	require.NoError(t, DB.Create(order).Error)
	require.NoError(t, ManualCompleteTopUp(order.TradeNo, "127.0.0.1"))
	paid, err := MatchaDeskEverPaid(user.Id)
	require.NoError(t, err)
	assert.False(t, paid)
	var evidence MatchaDeskPaidEvidence
	require.NoError(t, DB.Where("trade_no = ?", order.TradeNo).First(&evidence).Error)
	assert.Equal(t, MatchaDeskPaidSourceManual, evidence.Source)
}

func TestMatchaDeskDisabledPaymentLeavesExistingSettlementUntouched(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "false")
	user := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	order := &TopUp{
		UserId: user.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-DISABLED",
		PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay,
		CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}
	require.NoError(t, DB.Create(order).Error)
	_, err := RechargeEpay(order.TradeNo, "alipay", "127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, common.TopUpStatusSuccess, GetTopUpByTradeNo(order.TradeNo).Status)
	paid, err := MatchaDeskEverPaid(user.Id)
	require.NoError(t, err)
	assert.False(t, paid)
	var evidenceCount int64
	require.NoError(t, DB.Model(&MatchaDeskPaidEvidence{}).Where("user_id = ?", user.Id).Count(&evidenceCount).Error)
	assert.Zero(t, evidenceCount)
}

func TestMatchaDeskMissingVerifiedPaymentAmountDoesNotQualify(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	stripeUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	stripeOrder := &TopUp{
		UserId: stripeUser.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-STRIPE-NO-EVIDENCE",
		PaymentMethod: PaymentMethodStripe, PaymentProvider: PaymentProviderStripe,
		CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}
	require.NoError(t, DB.Create(stripeOrder).Error)
	require.NoError(t, Recharge(stripeOrder.TradeNo, "", ""))
	paid, err := MatchaDeskEverPaid(stripeUser.Id)
	require.NoError(t, err)
	assert.False(t, paid)

	creemUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	creemOrder := &TopUp{
		UserId: creemUser.Id, Amount: 100, Money: 9, TradeNo: "MATCHA-CREEM-NO-EVIDENCE",
		PaymentMethod: PaymentMethodCreem, PaymentProvider: PaymentProviderCreem,
		CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}
	require.NoError(t, DB.Create(creemOrder).Error)
	require.NoError(t, RechargeCreem(creemOrder.TradeNo, "", "", ""))
	paid, err = MatchaDeskEverPaid(creemUser.Id)
	require.NoError(t, err)
	assert.False(t, paid)
}

func TestMatchaDeskStoresVerifiedPaidAmountInsteadOfNominalOrderMoney(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	user := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	order := &TopUp{
		UserId: user.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-STRIPE-DISCOUNT",
		PaymentMethod: PaymentMethodStripe, PaymentProvider: PaymentProviderStripe,
		CreateTime: common.GetTimestamp(), Status: common.TopUpStatusPending,
	}
	require.NoError(t, DB.Create(order).Error)
	require.NoError(t, Recharge(order.TradeNo, "", "", 1))
	var evidence MatchaDeskPaidEvidence
	require.NoError(t, DB.Where("trade_no = ?", order.TradeNo).First(&evidence).Error)
	assert.Equal(t, 1.0, evidence.Money)
}

func TestMatchaDeskSettlementMarkerRollsBackWithPaymentTransaction(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	user := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp := &TopUp{
		UserId: user.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-ROLLBACK",
		PaymentMethod: "stripe", PaymentProvider: PaymentProviderStripe,
		Status: common.TopUpStatusSuccess,
	}
	err := DB.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, recordMatchaDeskExternalTopUpTx(tx, topUp, 10))
		return errors.New("rollback marker")
	})
	require.Error(t, err)
	paid, err := MatchaDeskEverPaid(user.Id)
	require.NoError(t, err)
	assert.False(t, paid)
}

func TestMatchaDeskBackfillCountsHistoricalPaymentsExceptManualAndIsIdempotent(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "false")
	now := common.GetTimestamp() - 120*24*60*60
	topUp := func(user *User, trade, method, provider string, amount int64, money float64, status string) *TopUp {
		order := &TopUp{
			UserId: user.Id, Amount: amount, Money: money, TradeNo: trade,
			PaymentMethod: method, PaymentProvider: provider,
			CreateTime: now - 10, CompleteTime: now, Status: status,
		}
		require.NoError(t, DB.Create(order).Error)
		return order
	}

	// Qualify: external success rows, including legacy rows without a provider.
	epayUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(epayUser, "MATCHA-BACKFILL-EPAY", "alipay", PaymentProviderEpay, 2, 14, common.TopUpStatusSuccess)
	insertMatchaDeskPaidLog(t, epayUser.Id, now, "Online top-up succeeded, amount added: 100, payment amount: 14.00", PaymentProviderEpay)
	legacyUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(legacyUser, "MATCHA-BACKFILL-LEGACY", "wxpay", "", 2, 14, common.TopUpStatusSuccess)
	legacyStripeUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(legacyStripeUser, "MATCHA-BACKFILL-LEGACY-STRIPE", PaymentMethodStripe, "", 2, 2, common.TopUpStatusSuccess)
	legacyOtherUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(legacyOtherUser, "MATCHA-BACKFILL-LEGACY-USDT", "usdt", "", 2, 14, common.TopUpStatusSuccess)
	twiceUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(twiceUser, "MATCHA-BACKFILL-TWICE-1", "alipay", PaymentProviderEpay, 2, 14, common.TopUpStatusSuccess)
	topUp(twiceUser, "MATCHA-BACKFILL-TWICE-2", PaymentMethodCreem, PaymentProviderCreem, 5, 5, common.TopUpStatusSuccess)
	subUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	require.NoError(t, DB.Create(&SubscriptionOrder{
		UserId: subUser.Id, Money: 9, TradeNo: "MATCHA-BACKFILL-SUB", PaymentMethod: PaymentMethodStripe,
		PaymentProvider: PaymentProviderStripe, ProviderPayload: `{"customer":"cus","currency":"USD","amount_total":"900","event_type":"checkout.session.completed"}`,
		CreateTime: now - 10, CompleteTime: now, Status: common.TopUpStatusSuccess,
	}).Error)

	// Manual completions: recorded since this patch, or by the older logs.
	manualUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	manualOrder := topUp(manualUser, "MATCHA-BACKFILL-MANUAL", "alipay", PaymentProviderEpay, 2, 14, common.TopUpStatusSuccess)
	require.NoError(t, DB.Create(&MatchaDeskPaidEvidence{
		UserId: manualUser.Id, TradeNo: manualOrder.TradeNo, Source: MatchaDeskPaidSourceManual,
		PaymentKind: matchaDeskPaymentKindTopUp, PaymentProvider: PaymentProviderEpay, CreatedAt: now,
	}).Error)
	manualLogUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(manualLogUser, "MATCHA-BACKFILL-MANUAL-LOG", "alipay", PaymentProviderEpay, 2, 14, common.TopUpStatusSuccess)
	insertMatchaDeskPaidLogOther(t, manualLogUser.Id, now+1, "管理员补单成功，充值金额: 100，支付金额：14.00", `{"callback_payment_method":"admin"}`)
	manualNewLogUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(manualNewLogUser, "MATCHA-BACKFILL-MANUAL-NEWLOG", "alipay", "", 2, 14, common.TopUpStatusSuccess)
	insertMatchaDeskPaidLog(t, manualNewLogUser.Id, now, "Administrator completed the order, amount added: 100, payment amount: 14.000000", "admin")
	// An administrator log long after the payment does not taint it.
	laterAdminUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(laterAdminUser, "MATCHA-BACKFILL-LATER-ADMIN", "alipay", PaymentProviderEpay, 2, 14, common.TopUpStatusSuccess)
	insertMatchaDeskPaidLog(t, laterAdminUser.Id, now+30*24*60*60, "Administrator completed the order, amount added: 100, payment amount: 14.000000", "admin")

	// Never qualify.
	skipped := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	topUp(skipped, "MATCHA-BACKFILL-BALANCE", PaymentMethodBalance, PaymentProviderBalance, 2, 10, common.TopUpStatusSuccess)
	topUp(skipped, "MATCHA-BACKFILL-ZERO", "alipay", PaymentProviderEpay, 2, 0, common.TopUpStatusSuccess)
	topUp(skipped, "MATCHA-BACKFILL-PENDING", "alipay", PaymentProviderEpay, 2, 14, common.TopUpStatusPending)
	topUp(skipped, "MATCHA-BACKFILL-NO-AMOUNT", "alipay", PaymentProviderEpay, 0, 14, common.TopUpStatusSuccess)
	topUp(skipped, "MATCHA-BACKFILL-UNKNOWN-PROVIDER", "alipay", "someday", 2, 14, common.TopUpStatusSuccess)
	require.NoError(t, DB.Create(&SubscriptionOrder{
		UserId: skipped.Id, Money: 9, TradeNo: "MATCHA-BACKFILL-SUB-TEST", PaymentMethod: PaymentMethodStripe,
		PaymentProvider: PaymentProviderStripe, ProviderPayload: `{"livemode":false,"amount_total":"900","event_type":"checkout.session.completed"}`,
		CreateTime: now - 10, CompleteTime: now, Status: common.TopUpStatusSuccess,
	}).Error)
	require.NoError(t, DB.Create(&SubscriptionOrder{
		UserId: skipped.Id, Money: 9, TradeNo: "MATCHA-BACKFILL-SUB-BALANCE", PaymentMethod: PaymentMethodBalance,
		PaymentProvider: PaymentProviderBalance, CreateTime: now - 10, CompleteTime: now, Status: common.TopUpStatusSuccess,
	}).Error)

	qualified := []*User{epayUser, legacyUser, legacyStripeUser, legacyOtherUser, twiceUser, subUser, laterAdminUser}
	notQualified := []*User{manualUser, manualLogUser, manualNewLogUser, skipped}

	dryRun, err := BackfillMatchaDeskPaid(false)
	require.NoError(t, err)
	assert.EqualValues(t, 8, dryRun.Eligible)
	assert.EqualValues(t, 7, dryRun.Accounts)
	assert.EqualValues(t, 3, dryRun.Manual)
	assert.EqualValues(t, 6, dryRun.Skipped, "pending orders are not scanned")
	assert.EqualValues(t, 17, dryRun.Scanned)
	assert.Zero(t, dryRun.Marked)
	for _, user := range qualified {
		paid, err := MatchaDeskEverPaid(user.Id)
		require.NoError(t, err)
		assert.False(t, paid, "dry run must not write")
	}

	apply, err := BackfillMatchaDeskPaid(true)
	require.NoError(t, err)
	assert.EqualValues(t, 7, apply.Marked)
	for _, user := range qualified {
		paid, err := MatchaDeskEverPaid(user.Id)
		require.NoError(t, err)
		assert.True(t, paid, "user %s", user.Username)
	}
	for _, user := range notQualified {
		paid, err := MatchaDeskEverPaid(user.Id)
		require.NoError(t, err)
		assert.False(t, paid, "user %s", user.Username)
	}
	var eligibility MatchaDeskPaidEligibility
	require.NoError(t, DB.Where("user_id = ?", epayUser.Id).First(&eligibility).Error)
	assert.Equal(t, MatchaDeskPaidSourceBackfill, eligibility.Source)
	assert.Equal(t, now, eligibility.FirstPaidAt)
	var legacyEvidence MatchaDeskPaidEvidence
	require.NoError(t, DB.Where("trade_no = ?", "MATCHA-BACKFILL-LEGACY-STRIPE").First(&legacyEvidence).Error)
	assert.Equal(t, PaymentProviderStripe, legacyEvidence.PaymentProvider)
	var otherEvidence MatchaDeskPaidEvidence
	require.NoError(t, DB.Where("trade_no = ?", "MATCHA-BACKFILL-LEGACY-USDT").First(&otherEvidence).Error)
	assert.Equal(t, PaymentProviderEpay, otherEvidence.PaymentProvider)

	repeat, err := BackfillMatchaDeskPaid(true)
	require.NoError(t, err)
	assert.Zero(t, repeat.Marked)
	assert.EqualValues(t, 8, repeat.Eligible)
	var evidenceCount int64
	require.NoError(t, DB.Model(&MatchaDeskPaidEvidence{}).Where("source = ?", MatchaDeskPaidSourceBackfill).Count(&evidenceCount).Error)
	assert.EqualValues(t, 8, evidenceCount)
}

func TestMatchaDeskEnabledWithoutPreparedTablesStillSettlesPayments(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	for _, table := range []any{&MatchaDeskPaidEvidence{}, &MatchaDeskPaidEligibility{}} {
		require.NoError(t, DB.Migrator().DropTable(table))
	}
	t.Cleanup(func() { require.NoError(t, PrepareMatchaDeskPaidSchema()) })
	require.True(t, common.MatchaDeskTicketsEnabled())
	user := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	for _, order := range []*TopUp{
		{UserId: user.Id, Amount: 2, Money: 14, TradeNo: "MATCHA-NOSCHEMA-EPAY", PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusPending},
		{UserId: user.Id, Amount: 2, Money: 14, TradeNo: "MATCHA-NOSCHEMA-MANUAL", PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusPending},
	} {
		require.NoError(t, DB.Create(order).Error)
	}
	_, err := RechargeEpay("MATCHA-NOSCHEMA-EPAY", "alipay", "127.0.0.1", 14)
	require.NoError(t, err)
	require.NoError(t, ManualCompleteTopUp("MATCHA-NOSCHEMA-MANUAL", "127.0.0.1"))
	assert.Equal(t, common.TopUpStatusSuccess, GetTopUpByTradeNo("MATCHA-NOSCHEMA-EPAY").Status)
	assert.Equal(t, common.TopUpStatusSuccess, GetTopUpByTradeNo("MATCHA-NOSCHEMA-MANUAL").Status)
	quota, err := GetUserQuota(user.Id, true)
	require.NoError(t, err)
	assert.Equal(t, 2*2*int(common.QuotaPerUnit), quota)
}

func TestMatchaDeskRemoteEligibleForAdminsRootAndPaidUsersOnly(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	admin := newMatchaDeskPaidUser(t, common.RoleAdminUser)
	root := newMatchaDeskPaidUser(t, common.RoleRootUser)
	unpaid := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	paidUser := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	require.NoError(t, DB.Create(&MatchaDeskPaidEligibility{UserId: paidUser.Id, Source: MatchaDeskPaidSourceExternal}).Error)
	for _, tc := range []struct {
		name string
		user *User
		want bool
	}{
		{"administrator without a payment", admin, true},
		{"root without a payment", root, true},
		{"ordinary user without a payment", unpaid, false},
		{"ordinary user who paid", paidUser, true},
	} {
		got, err := MatchaDeskRemoteEligible(tc.user.Id, tc.user.Role)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
	got, err := MatchaDeskRemoteEligible(0, common.RoleRootUser)
	require.NoError(t, err)
	assert.False(t, got, "no user, no ticket")

	// Administrators and root are not recorded as paid: no fake marker.
	for _, user := range []*User{admin, root} {
		everPaid, err := MatchaDeskEverPaid(user.Id)
		require.NoError(t, err)
		assert.False(t, everPaid)
	}
	var rows int64
	require.NoError(t, DB.Model(&MatchaDeskPaidEligibility{}).Count(&rows).Error)
	assert.Equal(t, int64(1), rows, "only the paying user has a row")

	// The marker is not even read for them: a site whose tables were never
	// prepared still lets administrators in and still refuses everyone else.
	require.NoError(t, DB.Migrator().DropTable(&MatchaDeskPaidEligibility{}))
	t.Cleanup(func() { require.NoError(t, PrepareMatchaDeskPaidSchema()) })
	got, err = MatchaDeskRemoteEligible(admin.Id, admin.Role)
	require.NoError(t, err)
	assert.True(t, got)
	_, err = MatchaDeskRemoteEligible(unpaid.Id, unpaid.Role)
	assert.Error(t, err, "ordinary users still need the marker table")
}

func TestMatchaDeskAdminPaidGrantRequiresEnabledOrdinaryTestAccount(t *testing.T) {
	setupMatchaDeskPaidTest(t)
	target := newMatchaDeskPaidUser(t, common.RoleCommonUser)
	operator := newMatchaDeskPaidUser(t, common.RoleAdminUser)
	require.ErrorIs(t, SetMatchaDeskPaidForTestAccount(target.Id, operator.Id), ErrMatchaDeskTestAccountRequired)
	require.NoError(t, SetMatchaDeskTestAccount(target.Id, operator.Id))
	require.NoError(t, SetMatchaDeskPaidForTestAccount(target.Id, operator.Id))
	paid, err := MatchaDeskEverPaid(target.Id)
	require.NoError(t, err)
	assert.True(t, paid)
	var auditCount int64
	require.NoError(t, DB.Model(&MatchaDeskAdminAudit{}).Where("target_user_id = ?", target.Id).Count(&auditCount).Error)
	assert.Equal(t, int64(2), auditCount)
	require.ErrorIs(t, ClearMatchaDeskTestAccount(target.Id, operator.Id), ErrMatchaDeskTestAccountRequired)
	paid, err = MatchaDeskEverPaid(target.Id)
	require.NoError(t, err)
	assert.True(t, paid)

	adminTarget := newMatchaDeskPaidUser(t, common.RoleAdminUser)
	require.ErrorIs(t, SetMatchaDeskTestAccount(adminTarget.Id, operator.Id), ErrMatchaDeskAdminTargetInvalid)
	require.ErrorIs(t, SetMatchaDeskTestAccount(operator.Id, operator.Id), ErrMatchaDeskAdminTargetInvalid)
}

func TestMatchaDeskPaidSchemaDialectMatrix(t *testing.T) {
	cases := []struct {
		name  string
		env   string
		open  func(string) gorm.Dialector
		type_ common.DatabaseType
	}{
		{name: "postgres", env: "MATCHA_TEST_POSTGRES_DSN", open: func(dsn string) gorm.Dialector {
			return postgresMigrationDialector{postgres.Dialector{Config: &postgres.Config{DSN: dsn}}}
		}, type_: common.DatabaseTypePostgreSQL},
		{name: "mysql", env: "MATCHA_TEST_MYSQL_DSN", open: func(dsn string) gorm.Dialector {
			return mysqlMigrationDialector{mysql.Dialector{Config: &mysql.Config{DSN: dsn}}}
		}, type_: common.DatabaseTypeMySQL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("%s is not set", tc.env)
			}
			db, err := gorm.Open(tc.open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = sqlDB.Close() })
			oldDB, oldLog := DB, LOG_DB
			oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
			DB, LOG_DB = db, db
			common.SetDatabaseTypes(tc.type_, tc.type_)
			initCol()
			t.Cleanup(func() {
				DB, LOG_DB = oldDB, oldLog
				common.SetDatabaseTypes(oldMain, oldLogType)
				initCol()
			})
			require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}, &Log{}, &SubscriptionOrder{}))
			_, signingKey, keyErr := ed25519.GenerateKey(rand.Reader)
			require.NoError(t, keyErr)
			t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "true")
			t.Setenv("MATCHA_DESK_TICKET_SEED", base64.RawURLEncoding.EncodeToString(signingKey.Seed()))
			user := &User{Username: "matcha-desk-matrix-user", AffCode: "matrix-user", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default"}
			require.NoError(t, db.Create(user).Error)
			completedAt := common.GetTimestamp()
			require.NoError(t, db.Create(&TopUp{
				UserId: user.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-MATRIX-PAY", PaymentMethod: PaymentMethodStripe,
				PaymentProvider: PaymentProviderStripe, CreateTime: completedAt - 1, CompleteTime: completedAt, Status: common.TopUpStatusSuccess,
			}).Error)
			require.NoError(t, db.Create(&TopUp{
				UserId: user.Id, Amount: 2, Money: 10, TradeNo: "MATCHA-MATRIX-MANUAL", PaymentMethod: "alipay",
				PaymentProvider: PaymentProviderEpay, CreateTime: completedAt - 1, CompleteTime: completedAt, Status: common.TopUpStatusSuccess,
			}).Error)
			require.NoError(t, db.Create(&Log{
				UserId: user.Id, Type: LogTypeTopup, CreatedAt: completedAt,
				Content: "Administrator completed the order, amount added: 100, payment amount: 10.000000",
				Other:   `{"admin_info":{"callback_payment_method":"admin"}}`,
			}).Error)
			require.NoError(t, PrepareMatchaDeskPaidSchema())
			require.NoError(t, PrepareMatchaDeskPaidSchema())
			require.True(t, MatchaDeskPaidSchemaReady())
			stats, backfillErr := BackfillMatchaDeskPaid(false)
			require.NoError(t, backfillErr)
			require.Zero(t, stats.Marked)
			require.EqualValues(t, 2, stats.Manual, "the administrator log in the same window excludes both orders")
			paid, paidErr := MatchaDeskEverPaid(user.Id)
			require.NoError(t, paidErr)
			require.False(t, paid)
			require.NoError(t, db.Where("trade_no = ?", "MATCHA-MATRIX-MANUAL").Delete(&TopUp{}).Error)
			require.NoError(t, db.Where("user_id = ?", user.Id).Delete(&Log{}).Error)
			for range 2 {
				stats, backfillErr = BackfillMatchaDeskPaid(true)
				require.NoError(t, backfillErr)
				require.EqualValues(t, 1, stats.Eligible)
			}
			paid, paidErr = MatchaDeskEverPaid(user.Id)
			require.NoError(t, paidErr)
			require.True(t, paid)
			// The live settlement path checks the tables inside its own transaction.
			buyer := &User{Username: "matcha-desk-matrix-buyer", AffCode: "matrix-buyer", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default"}
			require.NoError(t, db.Create(buyer).Error)
			require.NoError(t, db.Create(&TopUp{
				UserId: buyer.Id, Amount: 2, Money: 14, TradeNo: "MATCHA-MATRIX-LIVE", PaymentMethod: "alipay",
				PaymentProvider: PaymentProviderEpay, CreateTime: completedAt, Status: common.TopUpStatusPending,
			}).Error)
			for range 2 {
				_, rechargeErr := RechargeEpay("MATCHA-MATRIX-LIVE", "alipay", "127.0.0.1", 14)
				require.NoError(t, rechargeErr)
			}
			paid, paidErr = MatchaDeskEverPaid(buyer.Id)
			require.NoError(t, paidErr)
			require.True(t, paid)
			operator := &User{Username: "matcha-desk-matrix-admin", AffCode: "matrix-admin", Role: common.RoleAdminUser, Status: common.UserStatusEnabled, Group: "default"}
			require.NoError(t, db.Create(operator).Error)
			testUser := &User{Username: "matcha-desk-matrix-test", AffCode: "matrix-test", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: "default"}
			require.NoError(t, db.Create(testUser).Error)
			require.NoError(t, SetMatchaDeskTestAccount(testUser.Id, operator.Id))
			require.NoError(t, SetMatchaDeskPaidForTestAccount(testUser.Id, operator.Id))
		})
	}
}
