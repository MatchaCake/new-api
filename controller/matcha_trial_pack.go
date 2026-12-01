package controller

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

// Fork (抹茶公益站): first-payment trial pack. See model/matcha_trial_pack.go
// for the settlement rules. Clients read data.trial_pack from
// GET /api/user/topup/info and order with POST /api/user/trial-pack/pay.

const epayTrialPackOrderName = "抹茶公益站赞助（新人体验包）"

// Error codes returned in the "code" field of trial-pack errors.
const (
	trialPackCodeDisabled           = "trial_pack_disabled"
	trialPackCodeNotEligible        = "trial_pack_not_eligible"
	trialPackCodeSoldOut            = "trial_pack_sold_out"
	trialPackCodeTooManyOrders      = "trial_pack_too_many_orders"
	trialPackCodePaymentUnavailable = "trial_pack_payment_unavailable"
	trialPackCodeInvalidRequest     = "trial_pack_invalid_request"
	trialPackCodeFailed             = "trial_pack_failed"
)

const trialPackReasonPaymentUnavailable = "payment_unavailable"

type trialPackPayRequest struct {
	PaymentMethod string `json:"payment_method"`
}

func trialPackError(c *gin.Context, code string, err error) {
	body := gin.H{"message": "error", "data": err.Error(), "code": code}
	var message *common.Message
	if errors.As(err, &message) {
		maps.Copy(body, message.Fields())
	}
	c.JSON(http.StatusOK, body)
}

// trialPackPayMoney is what the buyer pays: PayAmount at the list price and
// the group's top-up ratio. Amount discounts never apply, and a group ratio
// below 1 is ignored, so the trial pack cannot stack with other offers.
func trialPackPayMoney(payAmount int, group string) float64 {
	ratio := common.GetTopupGroupRatio(group)
	if ratio < 1 {
		ratio = 1
	}
	return decimal.NewFromInt(int64(payAmount)).
		Mul(decimal.NewFromFloat(operation_setting.Price)).
		Mul(decimal.NewFromFloat(ratio)).
		Round(2).
		InexactFloat64()
}

// trialPackPayMethods lists the Epay method types the trial pack accepts.
func trialPackPayMethods() []string {
	methods := make([]string, 0, len(operation_setting.PayMethods))
	if !isEpayTopUpEnabled() {
		return methods
	}
	for _, method := range operation_setting.PayMethods {
		if t := method["type"]; t != "" {
			methods = append(methods, t)
		}
	}
	return methods
}

// addTrialPackInfo adds data["trial_pack"] to the top-up info response. When
// the trial pack is switched off the response is left exactly as before.
func addTrialPackInfo(c *gin.Context, data gin.H) {
	setting := operation_setting.GetMatchaTrialPackSetting()
	if !setting.Active() {
		return
	}
	userId := c.GetInt("id")
	if userId <= 0 {
		return
	}
	group, err := model.GetUserGroup(userId, false)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Trial pack info failed to read user group user_id=%d error=%q", userId, err.Error()))
		return
	}
	status, err := model.GetTrialPackStatus(userId, setting.DailyLimit)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Trial pack info failed to read eligibility user_id=%d error=%q", userId, err.Error()))
		return
	}
	payMethods := trialPackPayMethods()
	eligible, reason := status.Eligible, status.Reason
	if eligible && len(payMethods) == 0 {
		eligible, reason = false, trialPackReasonPaymentUnavailable
	}
	data["trial_pack"] = gin.H{
		"eligible":      eligible,
		"reason":        reason,
		"pay_amount":    setting.PayAmount,
		"credit_amount": setting.CreditAmount,
		"bonus_amount":  setting.BonusAmount(),
		"price":         trialPackPayMoney(setting.PayAmount, group),
		"currency":      "CNY",
		"pay_methods":   payMethods,
		"claimed":       status.Claimed,
	}
}

// RequestTrialPackPay creates a trial-pack Epay order. The amount and price
// are fixed by the server; the request only chooses the payment method.
func RequestTrialPackPay(c *gin.Context) {
	setting := operation_setting.GetMatchaTrialPackSetting()
	if !setting.Active() {
		trialPackError(c, trialPackCodeDisabled, common.NewMessage("The trial pack is not available"))
		return
	}
	var req trialPackPayRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		trialPackError(c, trialPackCodeInvalidRequest, common.NewMessage("Invalid parameters"))
		return
	}
	if !isEpayTopUpEnabled() || !operation_setting.ContainsPayMethod(req.PaymentMethod) {
		trialPackError(c, trialPackCodePaymentUnavailable, common.NewMessage("Payment method does not exist"))
		return
	}
	client := GetEpayClient()
	if client == nil {
		trialPackError(c, trialPackCodePaymentUnavailable, common.NewMessage("Payment information has not been configured by administrator"))
		return
	}

	id := c.GetInt("id")
	creditQuota, err := model.TrialPackQuota(setting.CreditAmount)
	if err != nil {
		trialPackError(c, trialPackCodeDisabled, common.NewMessage("The trial pack is not available"))
		return
	}
	bonusQuota, err := model.TrialPackQuota(setting.BonusAmount())
	if err != nil || bonusQuota <= 0 {
		trialPackError(c, trialPackCodeDisabled, common.NewMessage("The trial pack is not available"))
		return
	}
	if err := model.ValidateTopUpQuotaCapacity(id, creditQuota); err != nil {
		trialPackError(c, trialPackCodeFailed, err)
		return
	}
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		trialPackError(c, trialPackCodeFailed, common.NewMessage("Failed to get the user group"))
		return
	}
	payMoney := trialPackPayMoney(setting.PayAmount, group)
	if payMoney < 0.01 {
		trialPackError(c, trialPackCodeFailed, common.NewMessage("Payment amount is too low"))
		return
	}

	tradeNo := fmt.Sprintf("%sUSR%dNO%s%d", model.TrialPackTradeNoPrefix, id, common.GetRandomString(6), time.Now().Unix())
	returnUrl, _ := url.Parse(paymentReturnPath("/usage-logs"))
	notifyUrl, _ := url.Parse(service.GetCallbackAddress() + "/api/user/epay/notify")
	topUp := &model.TopUp{
		UserId:          id,
		Amount:          int64(setting.PayAmount), // only what is paid for; the bonus is added on settlement
		Money:           payMoney,
		TradeNo:         tradeNo,
		PaymentMethod:   req.PaymentMethod,
		PaymentProvider: model.PaymentProviderEpay,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	if err := model.CreateTrialPackOrder(topUp, bonusQuota, setting.DailyLimit); err != nil {
		switch {
		case errors.Is(err, model.ErrTrialPackNotEligible):
			trialPackError(c, trialPackCodeNotEligible, err)
		case errors.Is(err, model.ErrTrialPackSoldOut):
			trialPackError(c, trialPackCodeSoldOut, err)
		case errors.Is(err, model.ErrTrialPackTooMany):
			trialPackError(c, trialPackCodeTooManyOrders, err)
		default:
			logger.LogError(c.Request.Context(), common.LogText("Trial pack failed to create order user_id=%d trade_no=%s error=%q", id, tradeNo, err.Error()))
			trialPackError(c, trialPackCodeFailed, common.NewMessage("Failed to create order"))
		}
		return
	}
	uri, params, err := startEpayPurchase(c.Request.Context(), client, &epay.PurchaseArgs{
		Type:           req.PaymentMethod,
		ServiceTradeNo: tradeNo,
		Name:           epayTrialPackOrderName,
		Money:          decimal.NewFromFloat(payMoney).StringFixed(2),
		Device:         epay.PC,
		NotifyUrl:      notifyUrl,
		ReturnUrl:      returnUrl,
	}, c.ClientIP(), operation_setting.GetPaymentSetting().EpaySkipCreateResponseVerify)
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Trial pack failed to start payment user_id=%d trade_no=%s payment_method=%s error=%q", id, tradeNo, req.PaymentMethod, epayStartErrorText(err)))
		if !errors.Is(err, errEpayCreateOutcomeUncertain) {
			if err := model.FailTrialPackOrder(tradeNo); err != nil {
				logger.LogError(c.Request.Context(), common.LogText("Trial pack failed to close the order trade_no=%s error=%q", tradeNo, err.Error()))
			}
		}
		trialPackError(c, trialPackCodeFailed, common.NewMessage("Failed to start payment"))
		return
	}
	logger.LogInfo(c.Request.Context(), common.LogText("Trial pack order created user_id=%d trade_no=%s payment_method=%s pay_amount=%d credit_amount=%d money=%.2f uri=%q", id, tradeNo, req.PaymentMethod, setting.PayAmount, setting.CreditAmount, payMoney, uri))
	uri, params = epayCheckoutFor(c, tradeNo, uri, params)
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": params, "url": uri, "trade_no": tradeNo})
}
