package middleware

// Fork-only (抹茶公益站): answer "insufficient quota" before the request body is
// read when the account has nothing that could pay for the request.
//
// Billing (service.NewBillingSession) normally runs only after the body has
// been read, decompressed, parsed and tokenized and after URLs in it have been
// downloaded, so an empty account could make the site do all of that for
// free. This check gives the same answer billing would give, earlier:
//
//   - wallet balance <= 0 and no active subscription → billing always refuses
//     (wallet path: "user quota insufficient"; subscription path: "no active
//     subscription"), whatever the model and price;
//   - the billing preference decides which of the two messages billing would
//     give, and whether a subscription or the wallet alone counts;
//   - when quota_setting.enable_free_model_pre_consume is off, a price-0 model
//     skips billing entirely and an empty account may call it, which cannot be
//     known without the model name from the body, so the check stands aside;
//   - Midjourney (/mj/) and Realtime (/v1/realtime) do not bill through
//     NewBillingSession: Midjourney compares the wallet with a per-call price
//     and lets some actions through without one, Realtime pre-consumes 0 for
//     per-call priced models, so an empty account could use them and the
//     check stands aside there too.
//
// Database errors let the request through; billing reports them as before.

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

// rejectUnfundedModelRequest answers the billing error and aborts when the
// account cannot pay for any priced request. It reports whether it aborted.
func rejectUnfundedModelRequest(c *gin.Context) bool {
	if !operation_setting.GetMatchaFundingPrecheckSetting().Enabled ||
		!operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
		return false
	}
	if matchaMidjourneyRoute(c) != "" || c.FullPath() == "/v1/realtime" {
		return false
	}
	userId := c.GetInt("id")
	if userId <= 0 {
		return false
	}
	apiErr := unfundedAccountError(c, userId)
	if apiErr == nil {
		return false
	}
	abortMatchaRelayError(c, apiErr)
	logger.LogInfo(c, common.LogText("user %d has no wallet balance or active subscription; answered %s before reading the request body", userId, apiErr.GetErrorCode()))
	return true
}

// unfundedAccountError returns the error billing would give this account for
// any priced request, or nil when some funding source may still pay.
func unfundedAccountError(c *gin.Context, userId int) *types.NewAPIError {
	userSetting, _ := common.GetContextKeyType[dto.UserSetting](c, constant.ContextKeyUserSetting)
	pref := common.NormalizeBillingPreference(userSetting.BillingPreference)

	walletQuota, walletKnown := 0, false
	walletEmpty := func() bool {
		// Authentication loaded the balance; only an empty one is re-read
		// the way billing reads it, so a top-up a moment ago is not missed.
		if cached := common.GetContextKeyInt(c, constant.ContextKeyUserQuota); cached > 0 {
			return false
		}
		if !walletKnown {
			quota, err := model.GetUserQuota(userId, false)
			if err != nil {
				return false
			}
			walletQuota, walletKnown = quota, true
		}
		return walletQuota <= 0
	}
	hasSubscription := func() bool {
		has, err := model.HasActiveUserSubscription(userId)
		return err != nil || has
	}

	switch pref {
	case "wallet_only":
		if walletEmpty() {
			return walletInsufficientError(c, walletQuota)
		}
	case "subscription_only":
		if !hasSubscription() {
			return subscriptionInsufficientError(c)
		}
	case "wallet_first":
		if walletEmpty() && !hasSubscription() {
			return subscriptionInsufficientError(c)
		}
	default: // subscription_first
		if walletEmpty() && !hasSubscription() {
			return walletInsufficientError(c, walletQuota)
		}
	}
	return nil
}

func walletInsufficientError(c *gin.Context, userQuota int) *types.NewAPIError {
	return types.NewErrorWithStatusCode(
		errors.New(i18n.T(c, i18n.MsgQuotaUserInsufficient, map[string]any{"Remaining": logger.FormatQuota(userQuota)})),
		types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
		types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
}

func subscriptionInsufficientError(c *gin.Context) *types.NewAPIError {
	return types.NewErrorWithStatusCode(
		errors.New(i18n.T(c, i18n.MsgQuotaSubscriptionInsufficient, map[string]any{"Error": "no active subscription"})),
		types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
		types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
}
