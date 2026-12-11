package controller

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestMatchaDeskSandboxCannotQualify(t *testing.T) {
	require.Zero(t, matchaDeskLivePaymentAmount(false, "1200", 100))
	require.Equal(t, 12.0, matchaDeskLivePaymentAmount(true, "1200", 100))
	require.Zero(t, matchaDeskPancakePaidAmount("12", "test", []byte(`{"data":{"paymentStatus":"succeeded"}}`)))
	require.Zero(t, matchaDeskPancakePaidAmount("12", "prod", []byte(`{"data":{"paymentStatus":"failed"}}`)))
	require.Equal(t, 12.0, matchaDeskPancakePaidAmount("12", "prod", []byte(`{"data":{"paymentStatus":"succeeded"}}`)))
}

// The Pancake handler takes the environment from the verified event: a
// production payment marks the account as paid, a sandbox one is credited
// without the mark, and a repeated delivery changes nothing.
func TestPancakeWebhookRecordsVerifiedPayment(t *testing.T) {
	oldDB, oldLog, oldRedis := model.DB, model.LOG_DB, common.RedisEnabled
	oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB, common.RedisEnabled = oldDB, oldLog, oldRedis
		common.SetDatabaseTypes(oldMain, oldLogType)
	})
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}, &model.Log{}, &model.SubscriptionPlan{}, &model.SubscriptionOrder{}, &model.UserSubscription{}))
	require.NoError(t, model.PrepareMatchaDeskPaidSchema())
	t.Setenv("MATCHA_DESK_TICKETS_ENABLED", "true")
	t.Setenv("MATCHA_DESK_TICKET_SEED", base64.RawURLEncoding.EncodeToString(make([]byte, 32)))
	plan := model.SubscriptionPlan{Title: "Pancake", PriceAmount: 2, Enabled: true, DurationUnit: "day", DurationValue: 1, TotalAmount: 5000}
	require.NoError(t, db.Create(&plan).Error)
	_ = model.PurgeSubscriptionPlanCache()
	t.Cleanup(func() { _ = model.PurgeSubscriptionPlanCache() })

	for i, tc := range []struct {
		name, mode   string
		subscription bool
		paid         bool
	}{
		{"prod", "prod", false, true}, {"test", "test", false, false},
		{"prod-sub", "prod", true, true}, {"test-sub", "test", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := model.User{Username: "pancake-" + tc.name, AffCode: "pc" + strconv.Itoa(i), Role: common.RoleCommonUser}
			require.NoError(t, db.Create(&user).Error)
			tradeNo := "WAFFO_PANCAKE-" + tc.name
			if tc.subscription {
				tradeNo = "WAFFO_PANCAKE_SUB-" + tc.name
				require.NoError(t, (&model.SubscriptionOrder{UserId: user.Id, PlanId: plan.Id, TradeNo: tradeNo, Money: 2,
					PaymentProvider: model.PaymentProviderWaffoPancake, PaymentMethod: model.PaymentMethodWaffoPancake, Status: common.TopUpStatusPending}).Insert())
			} else {
				require.NoError(t, (&model.TopUp{UserId: user.Id, TradeNo: tradeNo, Amount: 2, Money: 2, CreditQuota: common.GetPointer(10000),
					PaymentProvider: model.PaymentProviderWaffoPancake, PaymentMethod: model.PaymentMethodWaffoPancake, Status: common.TopUpStatusPending}).Insert())
			}
			event := &service.WaffoPancakeWebhookEvent{
				EventType: "order.completed", Mode: tc.mode,
				Data: service.WaffoPancakeWebhookData{OrderMerchantExternalID: tradeNo, Amount: "2.00",
					MerchantProvidedBuyerIdentity: service.WaffoPancakeBuyerIdentityFromUserID(user.Id)},
			}
			for range 2 {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
				handleWaffoPancakeOrderCompleted(c, event, []byte(`{"data":{"paymentStatus":"succeeded"}}`))
				require.Equal(t, http.StatusOK, w.Code)
			}
			if !tc.subscription {
				quota, err := model.GetUserQuota(user.Id, true)
				require.NoError(t, err)
				require.Equal(t, 10000, quota)
			}
			paid, err := model.MatchaDeskEverPaid(user.Id)
			require.NoError(t, err)
			require.Equal(t, tc.paid, paid)
		})
	}
}
