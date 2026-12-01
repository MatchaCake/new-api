package controller

import (
	"bytes"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Fork tests for the trial-pack endpoints (matcha_trial_pack.go), driven
// through the real handlers and the signed Epay RSA callback.

const trialCtlUSD = 500000

func setTrialPackOptionsForTest(t *testing.T, values map[string]string) {
	t.Helper()
	require.NoError(t, config.UpdateConfigFromMap(config.GlobalConfig.Get("matcha_trial_pack"), values))
}

func setupTrialPackControllerTest(t *testing.T) (matchaEpayRSATestKeys, *gorm.DB) {
	t.Helper()
	keys := setupEpayRelayTest(t)
	startFakeEpayGateway(t, keys)
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.Log{}, &model.SubscriptionOrder{}, &model.MatchaTrialPackOrder{}))

	oldQuotaPerUnit, oldPrice, oldPercent := common.QuotaPerUnit, operation_setting.Price, common.AffTopUpRebatePercent
	oldRatio := common.TopupGroupRatio2JSONString()
	oldDiscount := operation_setting.GetPaymentSetting().AmountDiscount
	old := operation_setting.GetMatchaTrialPackSetting()
	t.Cleanup(func() {
		common.QuotaPerUnit, operation_setting.Price, common.AffTopUpRebatePercent = oldQuotaPerUnit, oldPrice, oldPercent
		_ = common.UpdateTopupGroupRatioByJSONString(oldRatio)
		operation_setting.GetPaymentSetting().AmountDiscount = oldDiscount
		setTrialPackOptionsForTest(t, map[string]string{
			"enabled": strconv.FormatBool(old.Enabled), "pay_amount": strconv.Itoa(old.PayAmount),
			"credit_amount": strconv.Itoa(old.CreditAmount), "daily_limit": strconv.Itoa(old.DailyLimit),
		})
	})
	common.QuotaPerUnit = trialCtlUSD
	operation_setting.Price = 7
	common.AffTopUpRebatePercent = 10
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(`{"default":1,"cheap":0.5,"dear":2}`))
	setTrialPackOptionsForTest(t, map[string]string{"enabled": "true", "pay_amount": "1", "credit_amount": "2", "daily_limit": "30"})
	return keys, db
}

func trialCreateUser(t *testing.T, db *gorm.DB, id int, group string, inviter int) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{Id: id, Username: "u" + strconv.Itoa(id), Group: group, InviterId: inviter,
		AffCode: "aff" + strconv.Itoa(id), Status: common.UserStatusEnabled}).Error)
}

func trialUserQuota(t *testing.T, db *gorm.DB, id int) int {
	t.Helper()
	var user model.User
	require.NoError(t, db.Select("quota").First(&user, id).Error)
	return user.Quota
}

func trialTopUpInfo(t *testing.T, userId int) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/user/topup/info", nil)
	c.Set("id", userId)
	GetTopUpInfo(c)
	var resp struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	require.True(t, resp.Success, w.Body.String())
	return resp.Data
}

type trialPayResponse struct {
	Message string            `json:"message"`
	Data    json.RawMessage   `json:"data"`
	URL     string            `json:"url"`
	TradeNo string            `json:"trade_no"`
	Code    string            `json:"code"`
	Params  map[string]string `json:"-"`
}

func trialPay(t *testing.T, userId int, body string) trialPayResponse {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/user/trial-pack/pay", bytes.NewBufferString(body))
	c.Request.Host = "router.example.com"
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", userId)
	RequestTrialPackPay(c)
	require.Equal(t, http.StatusOK, w.Code)
	var resp trialPayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	if resp.Message == "success" {
		require.NoError(t, json.Unmarshal(resp.Data, &resp.Params))
	}
	return resp
}

// trialCallback delivers a platform-signed Epay notify for tradeNo.
func trialCallback(t *testing.T, signer *rsa.PrivateKey, tradeNo string, money string) string {
	t.Helper()
	params := map[string]string{"pid": matchaEpayTestMerchantID, "trade_no": "P-" + tradeNo, "out_trade_no": tradeNo, "type": "alipay",
		"trade_status": epay.StatusTradeSuccess, "name": epayTrialPackOrderName, "money": money, "timestamp": "1721206072"}
	values := url.Values{"sign": {matchaEpaySign(t, signer, params)}, "sign_type": {"RSA"}}
	for key, value := range params {
		values.Set(key, value)
	}
	router := gin.New()
	router.Any("/api/user/epay/notify", EpayNotify)
	request := httptest.NewRequest(http.MethodPost, "/api/user/epay/notify", strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder.Body.String()
}

func TestTrialPackOffLeavesEverythingAsBefore(t *testing.T) {
	_, db := setupTrialPackControllerTest(t)
	trialCreateUser(t, db, 1, "default", 0)

	on := trialTopUpInfo(t, 1)
	require.Contains(t, on, "trial_pack")
	delete(on, "trial_pack")

	setTrialPackOptionsForTest(t, map[string]string{"enabled": "false"})
	off := trialTopUpInfo(t, 1)
	assert.NotContains(t, off, "trial_pack")
	assert.Equal(t, on, off, "switched off, the info response is the original one")

	// An invalid configuration behaves exactly like switched off.
	setTrialPackOptionsForTest(t, map[string]string{"enabled": "true", "credit_amount": "0"})
	assert.Equal(t, off, trialTopUpInfo(t, 1))

	setTrialPackOptionsForTest(t, map[string]string{"enabled": "false", "credit_amount": "2"})
	resp := trialPay(t, 1, `{"payment_method":"alipay"}`)
	assert.Equal(t, "error", resp.Message)
	assert.Equal(t, "trial_pack_disabled", resp.Code)
	var topUps, rows int64
	require.NoError(t, db.Model(&model.TopUp{}).Count(&topUps).Error)
	require.NoError(t, db.Model(&model.MatchaTrialPackOrder{}).Count(&rows).Error)
	assert.Zero(t, topUps, "nothing is written while switched off")
	assert.Zero(t, rows)
}

func TestTrialPackInfoReportsEligibilityAndPrice(t *testing.T) {
	_, db := setupTrialPackControllerTest(t)
	trialCreateUser(t, db, 1, "default", 0)
	trialCreateUser(t, db, 2, "dear", 0)
	trialCreateUser(t, db, 3, "cheap", 0)

	info := trialTopUpInfo(t, 1)["trial_pack"].(map[string]any)
	assert.Equal(t, true, info["eligible"])
	assert.Equal(t, "", info["reason"])
	assert.Equal(t, float64(1), info["pay_amount"])
	assert.Equal(t, float64(2), info["credit_amount"])
	assert.Equal(t, float64(1), info["bonus_amount"])
	assert.Equal(t, float64(7), info["price"])
	assert.Equal(t, "CNY", info["currency"])
	assert.Equal(t, []any{"alipay"}, info["pay_methods"])
	assert.Equal(t, false, info["claimed"])

	assert.Equal(t, float64(14), trialTopUpInfo(t, 2)["trial_pack"].(map[string]any)["price"], "a dearer group pays its ratio")
	assert.Equal(t, float64(7), trialTopUpInfo(t, 3)["trial_pack"].(map[string]any)["price"], "a cheaper group gets no extra discount")

	require.NoError(t, db.Create(&model.TopUp{UserId: 1, Amount: 5, Money: 35, TradeNo: "USR1NOold", PaymentProvider: model.PaymentProviderEpay,
		Status: common.TopUpStatusSuccess}).Error)
	info = trialTopUpInfo(t, 1)["trial_pack"].(map[string]any)
	assert.Equal(t, false, info["eligible"])
	assert.Equal(t, "already_paid", info["reason"])

	operation_setting.PayMethods = nil
	info = trialTopUpInfo(t, 2)["trial_pack"].(map[string]any)
	assert.Equal(t, false, info["eligible"])
	assert.Equal(t, "payment_unavailable", info["reason"])
}

func TestTrialPackPayUsesTheServerPriceWhateverTheRequestSays(t *testing.T) {
	keys, db := setupTrialPackControllerTest(t)
	gateway := startFakeEpayGateway(t, keys)
	trialCreateUser(t, db, 1, "cheap", 0)
	// A $1 amount discount for ordinary top-ups must not reach the trial pack.
	operation_setting.GetPaymentSetting().AmountDiscount = map[int]float64{1: 0.5, 2: 0.5}

	resp := trialPay(t, 1, `{"payment_method":"alipay","amount":100,"money":0.01,"credit_amount":50}`)
	require.Equal(t, "success", resp.Message)
	assert.True(t, strings.HasPrefix(resp.TradeNo, "TRIALUSR1NO"), resp.TradeNo)
	assert.Empty(t, resp.Params)
	assert.Equal(t, fakeEpayGatewayJumpURL, resp.URL)
	order := gateway.last(t)
	assert.Equal(t, resp.TradeNo, order.Get("out_trade_no"))
	assert.Equal(t, "7.00", order.Get("money"))
	assert.Equal(t, epayTrialPackOrderName, order.Get("name"))

	topUp := model.GetTopUpByTradeNo(resp.TradeNo)
	require.NotNil(t, topUp)
	assert.Equal(t, int64(1), topUp.Amount)
	assert.Equal(t, 7.0, topUp.Money)
	assert.Equal(t, common.TopUpStatusPending, topUp.Status)
	assert.Equal(t, model.PaymentProviderEpay, topUp.PaymentProvider)
	var row model.MatchaTrialPackOrder
	require.NoError(t, db.Where("trade_no = ?", resp.TradeNo).First(&row).Error)
	assert.Equal(t, model.TrialPackStatusPending, row.Status)
	assert.Equal(t, trialCtlUSD, row.BonusQuota)
}

func TestTrialPackPayRefusals(t *testing.T) {
	_, db := setupTrialPackControllerTest(t)
	trialCreateUser(t, db, 1, "default", 0)
	trialCreateUser(t, db, 2, "default", 0)
	trialCreateUser(t, db, 3, "default", 0)

	assert.Equal(t, "trial_pack_invalid_request", trialPay(t, 1, `not json`).Code)
	assert.Equal(t, "trial_pack_payment_unavailable", trialPay(t, 1, `{"payment_method":"stripe"}`).Code)
	assert.Equal(t, "trial_pack_payment_unavailable", trialPay(t, 1, `{}`).Code)

	require.NoError(t, db.Create(&model.TopUp{UserId: 1, Amount: 5, Money: 35, TradeNo: "USR1NOold", PaymentProvider: model.PaymentProviderEpay,
		Status: common.TopUpStatusSuccess}).Error)
	refused := trialPay(t, 1, `{"payment_method":"alipay"}`)
	assert.Equal(t, "error", refused.Message)
	assert.Equal(t, "trial_pack_not_eligible", refused.Code)

	setTrialPackOptionsForTest(t, map[string]string{"daily_limit": "1"})
	require.Equal(t, "success", trialPay(t, 2, `{"payment_method":"alipay"}`).Message)
	assert.Equal(t, "trial_pack_sold_out", trialPay(t, 3, `{"payment_method":"alipay"}`).Code)
	info := trialTopUpInfo(t, 3)["trial_pack"].(map[string]any)
	assert.Equal(t, "sold_out_today", info["reason"])

	setTrialPackOptionsForTest(t, map[string]string{"daily_limit": "0"})
	for i := 1; i < model.TrialPackMaxOrdersPerDay; i++ {
		require.Equal(t, "success", trialPay(t, 2, `{"payment_method":"alipay"}`).Message)
	}
	assert.Equal(t, "trial_pack_too_many_orders", trialPay(t, 2, `{"payment_method":"alipay"}`).Code)

	var orders int64
	require.NoError(t, db.Model(&model.TopUp{}).Where("user_id IN ?", []int{1, 3}).Where("status = ?", common.TopUpStatusPending).Count(&orders).Error)
	assert.Zero(t, orders, "refused requests create no order")
}

func TestTrialPackEndToEndThroughTheSignedCallback(t *testing.T) {
	keys, db := setupTrialPackControllerTest(t)
	trialCreateUser(t, db, 10, "default", 0)
	trialCreateUser(t, db, 11, "default", 10)

	first := trialPay(t, 11, `{"payment_method":"alipay"}`)
	second := trialPay(t, 11, `{"payment_method":"alipay"}`)
	require.Equal(t, "success", first.Message)
	require.Equal(t, "success", second.Message)

	// A validly signed callback for less than the order is refused.
	assert.Equal(t, "fail", trialCallback(t, keys.platform, first.TradeNo, "0.01"))
	assert.Equal(t, "fail", trialCallback(t, keys.platform, first.TradeNo, "6.99"))
	assert.Zero(t, trialUserQuota(t, db, 11))
	assert.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(first.TradeNo).Status)

	assert.Equal(t, "success", trialCallback(t, keys.platform, first.TradeNo, "7.00"))
	assert.Equal(t, 2*trialCtlUSD, trialUserQuota(t, db, 11), "7 CNY buys $2 once")
	assert.Equal(t, "success", trialCallback(t, keys.platform, first.TradeNo, "7.00"), "replay acknowledged")
	assert.Equal(t, 2*trialCtlUSD, trialUserQuota(t, db, 11), "replay credits nothing")

	info := trialTopUpInfo(t, 11)["trial_pack"].(map[string]any)
	assert.Equal(t, true, info["claimed"])
	assert.Equal(t, false, info["eligible"])
	assert.Equal(t, "already_paid", info["reason"])
	assert.Equal(t, "trial_pack_not_eligible", trialPay(t, 11, `{"payment_method":"alipay"}`).Code)

	// The second order opened earlier is still honoured at what was paid.
	assert.Equal(t, "success", trialCallback(t, keys.platform, second.TradeNo, "7.00"))
	assert.Equal(t, 3*trialCtlUSD, trialUserQuota(t, db, 11))

	var inviter model.User
	require.NoError(t, db.Select("aff_quota").First(&inviter, 10).Error)
	assert.Equal(t, 2*trialCtlUSD/10, inviter.AffQuota, "10% of the $1 paid per order, never of the bonus")

	var logs int64
	require.NoError(t, db.Model(&model.Log{}).Where("user_id = ? AND type = ? AND content LIKE ?", 11, model.LogTypeTopup, "%Trial pack bonus%").Count(&logs).Error)
	assert.Equal(t, int64(1), logs)
}

// An order the gateway refused gives its slot back at once and does not use up
// the account's orders; one that may have reached the gateway keeps both.
func TestTrialPackRefusedByTheGatewayHoldsNoSlot(t *testing.T) {
	keys, db := setupTrialPackControllerTest(t)
	gateway := startFakeEpayGateway(t, keys)
	trialCreateUser(t, db, 1, "default", 0)
	trialCreateUser(t, db, 2, "default", 0)
	setTrialPackOptionsForTest(t, map[string]string{"daily_limit": "1"})
	reason := func(id int) any { return trialTopUpInfo(t, id)["trial_pack"].(map[string]any)["reason"] }

	gateway.reply = func(w http.ResponseWriter, _ *http.Request) {
		gateway.answer(t, w, keys.platform, map[string]string{"code": "-1", "msg": "closed"})
	}
	for range model.TrialPackMaxOrdersPerDay + 1 {
		refused := trialPay(t, 1, `{"payment_method":"alipay"}`)
		assert.Equal(t, "error", refused.Message)
		assert.Equal(t, "trial_pack_failed", refused.Code)
	}
	assert.Equal(t, "", reason(1), "refused orders are not held against the account")
	assert.Equal(t, "", reason(2), "nor against the day")
	var row model.MatchaTrialPackOrder
	require.NoError(t, db.Where("trade_no = ?", gateway.last(t).Get("out_trade_no")).First(&row).Error)
	assert.Equal(t, model.TrialPackStatusFailed, row.Status)
	// Nobody has a payment page for it, so even a signed callback changes nothing.
	assert.Equal(t, "fail", trialCallback(t, keys.platform, row.TradeNo, "7.00"))
	assert.Zero(t, trialUserQuota(t, db, 1))

	gateway.reply = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	assert.Equal(t, "trial_pack_failed", trialPay(t, 1, `{"payment_method":"alipay"}`).Code)
	assert.Equal(t, "sold_out_today", reason(2), "the outcome is unknown: the slot stays taken")
	unknown := gateway.last(t).Get("out_trade_no")
	assert.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(unknown).Status)
	assert.Equal(t, "success", trialCallback(t, keys.platform, unknown, "7.00"))
	assert.Equal(t, 2*trialCtlUSD, trialUserQuota(t, db, 1), "and a payment still settles with the bonus")
}

func TestOrdinaryOneDollarTopUpGetsNoBonus(t *testing.T) {
	keys, db := setupTrialPackControllerTest(t)
	gateway := startFakeEpayGateway(t, keys)
	trialCreateUser(t, db, 20, "default", 0)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/user/pay", bytes.NewBufferString(`{"amount":1,"payment_method":"alipay"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", 20)
	RequestEpay(c)
	require.Contains(t, w.Body.String(), `"message":"success"`)
	order := gateway.last(t)
	assert.Equal(t, "7.00", order.Get("money"))

	assert.Equal(t, "success", trialCallback(t, keys.platform, order.Get("out_trade_no"), "7.00"))
	assert.Equal(t, trialCtlUSD, trialUserQuota(t, db, 20), "the ordinary page pays $1, gets $1")
	info := trialTopUpInfo(t, 20)["trial_pack"].(map[string]any)
	assert.Equal(t, "already_paid", info["reason"], "and the account has now paid")
}
