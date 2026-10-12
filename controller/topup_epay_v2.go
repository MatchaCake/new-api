package controller

import (
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/epayv2"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/Calcium-Ion/go-epay/epay"
)

// Fork: the Epay callbacks verify with getEpayService instead of
// GetEpayClient. The signature type and both RSA keys come from upstream's
// payment settings; in RSA mode the fork verifies with pkg/epayv2 instead of
// go-epay. Orders are started by upstream's startEpayPurchase with
// GetEpayClient, never by the client returned here: in RSA mode its Purchase
// returns the order signed with the merchant key, which must stay on the server.
//
// In RSA mode every merchant of a gateway shares the platform key, so a valid
// signature does not prove a callback is ours. pkg/epayv2 also requires the
// callback's pid to be this merchant, and the handlers require the paid amount
// to equal the stored order (epayV2AmountMismatch).

func isEpayRSA() bool {
	return operation_setting.GetPaymentSetting().EpaySignType == operation_setting.EpaySignTypeRSA
}

// getEpayService returns nil (never a typed nil) when Epay is not usable, so
// callers' `client == nil` checks work through the epay.Service type.
func getEpayService() epay.Service {
	if isEpayRSA() {
		return getEpayV2Client()
	}
	if client := GetEpayClient(); client != nil {
		return client
	}
	return nil
}

func getEpayV2Client() epay.Service {
	paymentSetting := operation_setting.GetPaymentSetting()
	if strings.TrimSpace(operation_setting.PayAddress) == "" ||
		strings.TrimSpace(operation_setting.EpayId) == "" ||
		strings.TrimSpace(paymentSetting.EpayMerchantPrivateKey) == "" ||
		strings.TrimSpace(paymentSetting.EpayPlatformPublicKey) == "" {
		return nil
	}
	client, err := epayv2.NewClient(
		operation_setting.EpayId,
		operation_setting.PayAddress,
		paymentSetting.EpayMerchantPrivateKey,
		paymentSetting.EpayPlatformPublicKey,
	)
	if err != nil {
		// The error names which key failed to parse; it never contains key material.
		common.SysError(common.LogText("Epay RSA client configuration invalid: %s", err.Error()))
		return nil
	}
	return client
}

// epayServicePartnerMatches is upstream's callback merchant check
// (epayCallbackPartnerMatches) for the client getEpayService returned: go-epay
// clients get upstream's check unchanged, and the RSA client must be this
// merchant's (its Verify already requires that; the handlers check again).
func epayServicePartnerMatches(service epay.Service, params map[string]string) bool {
	switch client := service.(type) {
	case *epay.Client:
		return epayCallbackPartnerMatches(client, params)
	case *epayv2.Client:
		return client.PartnerID != "" && params["pid"] == client.PartnerID
	default:
		return false
	}
}

// epayV2AmountMismatch rejects RSA callbacks whose paid amount differs from
// the stored order. MD5 behavior is unchanged.
func epayV2AmountMismatch(expected float64, callbackMoney string) bool {
	return isEpayRSA() && !epayv2.AmountMatches(expected, callbackMoney)
}

var epayOpaqueText = regexp.MustCompile(`[A-Za-z0-9+/=_%-]{40,}`)

// epayStartErrorText is what the log says about an order startEpayPurchase
// could not start. It keeps the kind of failure ("epay: response missing
// signature", "epay: invalid signature", the gateway's code and message), but
// part of the text is chosen by the gateway: its length is bounded and
// anything that could be a signature or a key is left out.
func epayStartErrorText(err error) string {
	text := []rune(epayOpaqueText.ReplaceAllString(err.Error(), "[...]"))
	if len(text) > 300 {
		return string(text[:300]) + "..."
	}
	return string(text)
}
