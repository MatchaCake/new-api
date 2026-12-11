package controller

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"math"
	"strconv"
	"strings"
)

// matchaDeskParseVerifiedPaymentAmount converts a signed/verified provider
// amount into display currency. A missing, malformed, zero, NaN or infinite
// amount returns zero; model settlement still proceeds, but the lifetime paid
// marker is not granted without positive callback evidence.
func matchaDeskParseVerifiedPaymentAmount(raw string, divisor float64) float64 {
	if divisor <= 0 || math.IsNaN(divisor) || math.IsInf(divisor, 0) {
		return 0
	}
	amount, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || amount <= 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return 0
	}
	amount /= divisor
	if amount <= 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return 0
	}
	return amount
}

// The provider defines order.completed as a successful initial payment.
// When a status is supplied as well, it must agree with the event.
func matchaDeskPancakePaidAmount(raw, mode string, body []byte) float64 {
	var event struct {
		Data struct {
			PaymentStatus *string `json:"paymentStatus"`
		} `json:"data"`
	}
	if mode != "prod" || common.Unmarshal(body, &event) != nil || (event.Data.PaymentStatus != nil && *event.Data.PaymentStatus != "succeeded") {
		return 0
	}
	return matchaDeskParseVerifiedPaymentAmount(raw, 1)
}

func matchaDeskLivePaymentAmount(live bool, raw string, divisor float64) float64 {
	if !live {
		return 0
	}
	return matchaDeskParseVerifiedPaymentAmount(raw, divisor)
}

func matchaDeskCreemPaidAmount(event *CreemWebhookEvent) float64 {
	live := !setting.CreemTestMode && setting.CreemWebhookSecret != "" && !strings.EqualFold(event.Object.Order.Mode, "test") && !strings.EqualFold(event.Object.Mode, "test")
	return matchaDeskLivePaymentAmount(live, strconv.Itoa(event.Object.Order.AmountPaid), 100)
}
