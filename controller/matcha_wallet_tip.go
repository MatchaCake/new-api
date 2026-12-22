package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Fork (抹茶公益站): tips to the authors of public desk pets. The money rules
// are in model/matcha_wallet_tip.go, the contract in docs/matcha/wallet-tip.md.
//
// All routes answer HTTP 200 with {"success", "message", "code", "data"},
// except a missing or refused confirmation, which keeps the site's own 403 and
// SECURITY_PROOF_* codes.

const (
	walletTipCodeDisabled           = "wallet_tip_disabled"
	walletTipCodeInvalid            = "wallet_tip_invalid_request"
	walletTipCodeVoucherInvalid     = "wallet_tip_voucher_invalid"
	walletTipCodeRequestsInProgress = "wallet_tip_requests_in_progress"
	walletTipCodeNotFound           = "wallet_tip_not_found"
	walletTipCodeFailed             = "wallet_tip_failed"

	walletTipMaxBody       = 8 << 10
	walletTipPageDefault   = 20
	walletTipPageMax       = 50
	walletTipMaxReasonRune = 200
)

// walletTipErrors gives every refusal its code and the text to show.
var walletTipErrors = []struct {
	err     error
	code    string
	message string
}{
	{model.ErrWalletTipUnavailable, walletTipCodeDisabled, "打赏暂未开放"},
	{model.ErrWalletTipInvalid, walletTipCodeInvalid, "请求格式不对"},
	{model.ErrWalletTipVoucher, walletTipCodeVoucherInvalid, "打赏凭条无效或已过期，请重新点打赏"},
	{model.ErrWalletTipVoucherUsed, "wallet_tip_voucher_used", "这张打赏凭条已经用过，请重新点打赏"},
	{model.ErrWalletTipSelf, "wallet_tip_self", "不能打赏自己"},
	{model.ErrWalletTipAmount, "wallet_tip_amount_out_of_range", "金额超出单笔范围"},
	{model.ErrWalletTipInsufficient, "wallet_tip_insufficient_balance", "站内余额不足"},
	{model.ErrWalletTipExceedsPaid, "wallet_tip_exceeds_paid", "超过可打赏的额度。只有自己充值、满等待时间、还没用掉的部分可以打赏"},
	{model.ErrWalletTipDailyLimit, "wallet_tip_daily_limit", "超过今天的打赏上限"},
	{model.ErrWalletTipPairLimit, "wallet_tip_daily_limit", "今天给这位作者打赏的次数已满"},
	{model.ErrWalletTipMonthlyLimit, "wallet_tip_monthly_limit", "超过 30 天的打赏上限"},
	{model.ErrWalletTipPayeeLimit, "wallet_tip_payee_limit", "这位作者今天收到的打赏已达上限"},
	{model.ErrWalletTipPayeeUnavailable, "wallet_tip_payee_unavailable", "这位作者现在不能接收打赏"},
	{model.ErrWalletTipPayerUnavailable, walletTipCodeFailed, "付款账号现在不可用"},
	{model.ErrWalletTipFrozen, "wallet_tip_frozen", "这个账号的打赏功能已被停用"},
	{model.ErrWalletTipIdempotency, "wallet_tip_idempotency_conflict", "这个请求编号已经用于另一笔打赏"},
	{model.ErrWalletTipNotFound, walletTipCodeNotFound, "没有这笔打赏"},
	{model.ErrWalletTipAlreadyReversed, "wallet_tip_already_reversed", "这笔打赏已经撤销过"},
	{model.ErrWalletTipNothingToReverse, "wallet_tip_nothing_to_reverse", "收款方没有余额可以扣回"},
	{model.ErrWalletTipOperatorForbidden, "wallet_tip_forbidden", "不能操作同级或更高权限的账号"},
}

func walletTipFail(c *gin.Context, code string, message string, data any) {
	c.JSON(http.StatusOK, gin.H{"success": false, "code": code, "message": message, "data": data})
}

// walletTipError answers a refusal, or logs an unexpected error and answers
// that it failed. It returns the code it sent.
func walletTipError(c *gin.Context, err error, data any) string {
	for _, known := range walletTipErrors {
		if errors.Is(err, known.err) {
			walletTipFail(c, known.code, known.message, data)
			return known.code
		}
	}
	logger.LogError(c.Request.Context(), common.LogText("wallet tip request failed: %s", err.Error()))
	walletTipFail(c, walletTipCodeFailed, "打赏没有完成，请稍后查看打赏记录", data)
	return walletTipCodeFailed
}

// walletTipLimits converts the options to quota, all in integers. ok is false
// when a dollar is not a whole number of quota divisible into cents.
func walletTipLimits(options operation_setting.MatchaWalletTipLimits) (limits model.WalletTipLimits, ok bool) {
	unit := int64(model.WalletTransferQuotaPerUnit())
	if float64(unit) != common.QuotaPerUnit || unit <= 0 || unit > model.WalletTransferMaxQuota || unit%100 != 0 {
		return limits, false
	}
	return model.WalletTipLimits{
		MinQuota: int64(options.MinCents) * (unit / 100), MaxQuota: int64(options.MaxCents) * (unit / 100),
		DailyQuota: int64(options.DailyUSD) * unit, MonthlyQuota: int64(options.MonthlyUSD) * unit,
		PayeeDailyQuota: int64(options.PayeeDailyUSD) * unit,
		PaidHoldSeconds: int64(options.PaidHoldHours) * 60 * 60,
	}, true
}

// activeWalletTipLimits is the one gate of tipping: switch, every limit,
// voucher key, database mode and the count of requests in progress must all be
// right, anything else is off.
func activeWalletTipLimits() (model.WalletTipLimits, bool) {
	options, on := operation_setting.GetMatchaWalletTipSetting().ActiveLimits()
	if !on || !model.WalletTipModeSupported() || !middleware.MatchaModelRequestsCounted() ||
		common.MatchaPetsPublicKeys(common.MatchaPetsVoucherPublicKeysEnv) == nil {
		return model.WalletTipLimits{}, false
	}
	return walletTipLimits(options)
}

// walletTipSent is a tip as the payer sees it: the author by pen name only.
type walletTipSent struct {
	walletTipReceived
	AuthorName string `json:"author_name"`
}

// walletTipReceived is a tip as the author sees it: nothing about the payer.
type walletTipReceived struct {
	TipId         string `json:"tip_id"`
	Quota         int    `json:"quota"`
	QuotaPerUnit  int    `json:"quota_per_unit"`
	Status        string `json:"status"`
	ReversedQuota int    `json:"reversed_quota"`
	PetId         string `json:"pet_id"`
	PetVersion    int    `json:"pet_version"`
	PetName       string `json:"pet_name"`
	CreatedAt     int64  `json:"created_at"`
}

func viewReceivedWalletTip(t *model.MatchaWalletTip) walletTipReceived {
	return walletTipReceived{
		TipId: t.TipId, Quota: t.Quota, QuotaPerUnit: t.QuotaPerUnit, Status: t.Status, ReversedQuota: t.ReversedQuota,
		PetId: t.PetId, PetVersion: t.PetVersion, PetName: t.PetName, CreatedAt: t.CreatedAt,
	}
}

func viewSentWalletTip(t *model.MatchaWalletTip) walletTipSent {
	return walletTipSent{walletTipReceived: viewReceivedWalletTip(t), AuthorName: t.AuthorName}
}

func answerWalletTip(c *gin.Context, tip *model.MatchaWalletTip, replayed bool) {
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": struct {
		walletTipSent
		// BalanceAfter is the payer's balance right after this tip.
		BalanceAfter int  `json:"balance_after"`
		Replayed     bool `json:"replayed"`
	}{viewSentWalletTip(tip), tip.PayerBalanceBefore - tip.Quota, replayed}})
}

// GetWalletTipAllowance tells the client whether tipping is on and what the
// account may give right now.
func GetWalletTipAllowance(c *gin.Context) {
	limits, on := activeWalletTipLimits()
	if !on {
		c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "code": walletTipCodeDisabled, "data": gin.H{"enabled": false}})
		return
	}
	userId := c.GetInt("id")
	allowance, err := model.GetWalletTipAllowance(userId, limits)
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	today := max(0, limits.DailyQuota-allowance.SentToday)
	month := max(0, limits.MonthlyQuota-allowance.SentLast30Days)
	most := min(allowance.Available(), limits.MaxQuota, today, month)
	if most < limits.MinQuota || allowance.SendFrozen {
		most = 0
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{
		"enabled": true, "frozen": allowance.SendFrozen, "quota_per_unit": model.WalletTransferQuotaPerUnit(),
		"balance": allowance.Balance, "available": allowance.Available(), "max_now": most,
		"min_quota": limits.MinQuota, "max_quota": limits.MaxQuota,
		"today_remaining": today, "month_remaining": month,
		"same_author_per_day": model.WalletTipPairDailyMax, "paid_hold_hours": limits.PaidHoldSeconds / 3600,
		"requests_in_progress": middleware.MatchaInFlightRequests(userId) > 0,
	}})
}

// lockWalletTipPayer lets one tip request of an account run at a time. A
// client that gave up waiting and sends the same request again, or asks by
// key, then waits for the first request and learns what became of it, instead
// of hearing that there is no tip while the first is still being written.
func lockWalletTipPayer(userId int) (unlock func()) {
	name := "wallet-tip:" + strconv.Itoa(userId)
	LockOrder(name)
	return func() { UnlockOrder(name) }
}

// CreateWalletTip makes one tip:
//
//	switch and format → earlier tip with this key → voucher → no request in
//	progress → confirmation (spent here) → one transaction
//
// The earlier tip comes before voucher and confirmation, so a client that lost
// the answer gets it again after both have expired.
func CreateWalletTip(c *gin.Context) {
	limits, on := activeWalletTipLimits()
	if !on {
		walletTipError(c, model.ErrWalletTipUnavailable, nil)
		return
	}
	identity, ok := middleware.GetSessionAuthIdentity(c)
	if !ok {
		walletTipError(c, model.ErrWalletTipInvalid, nil)
		return
	}
	var request struct {
		Voucher        string `json:"voucher"`
		Quota          int64  `json:"quota"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, walletTipMaxBody)
	if err := common.DecodeJsonBody(c.Request.Body, &request); err != nil || request.Quota <= 0 ||
		request.Quota > model.WalletTransferMaxQuota || !model.ValidWalletTransferKey(request.IdempotencyKey) {
		walletTipError(c, model.ErrWalletTipInvalid, nil)
		return
	}
	defer lockWalletTipPayer(identity.UserID)()
	quota := int(request.Quota)
	earlier, err := model.ReplayWalletTip(identity.UserID, request.IdempotencyKey, quota, request.Voucher)
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	if earlier != nil {
		answerWalletTip(c, earlier, true)
		return
	}
	voucher, err := model.VerifyWalletTipVoucher(request.Voucher, common.MatchaPetsPublicKeys(common.MatchaPetsVoucherPublicKeysEnv), time.Now())
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	order, err := model.ResolveWalletTipOrder(identity.UserID, quota, request.IdempotencyKey, *voucher)
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	if request.Quota < limits.MinQuota || request.Quota > limits.MaxQuota {
		walletTipError(c, model.ErrWalletTipAmount, gin.H{"min_quota": limits.MinQuota, "max_quota": limits.MaxQuota})
		return
	}
	release, free := middleware.MatchaHoldModelRequests(identity.UserID)
	if !free {
		walletTipFail(c, walletTipCodeRequestsInProgress, "有请求还在进行，等它完成再打赏", nil)
		return
	}
	defer release()
	confirmed, err := common.Marshal(service.WalletTipVerificationContext{
		Payee: voucher.Payee, Quota: request.Quota, PetId: voucher.PetId, IdempotencyKey: request.IdempotencyKey,
	})
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	if middleware.RequireSecurityProof(c, service.VerificationOperation{Scope: service.VerificationScopeWalletTip, Context: confirmed}) == nil {
		return
	}
	tip, replayed, err := model.CreateWalletTip(order, limits)
	if err != nil {
		walletTipError(c, err, walletTipRefusalData(err, identity.UserID, limits))
		return
	}
	answerWalletTip(c, tip, replayed)
}

// walletTipRefusalData adds the payer's own remaining figures to a refusal
// they explain. Nothing is said about the author's side.
func walletTipRefusalData(err error, userId int, limits model.WalletTipLimits) any {
	switch {
	case errors.Is(err, model.ErrWalletTipPairLimit):
		return gin.H{"limit": "same_author", "same_author_per_day": model.WalletTipPairDailyMax}
	case errors.Is(err, model.ErrWalletTipInsufficient), errors.Is(err, model.ErrWalletTipExceedsPaid),
		errors.Is(err, model.ErrWalletTipDailyLimit), errors.Is(err, model.ErrWalletTipMonthlyLimit):
		allowance, err := model.GetWalletTipAllowance(userId, limits)
		if err != nil {
			return nil
		}
		return gin.H{
			"available":       allowance.Available(),
			"today_remaining": max(0, limits.DailyQuota-allowance.SentToday),
			"month_remaining": max(0, limits.MonthlyQuota-allowance.SentLast30Days),
		}
	}
	return nil
}

// GetWalletTipByKey answers whether the payer's request with this key made a
// tip, after any request of the account still in progress. It works while
// tipping is switched off.
func GetWalletTipByKey(c *gin.Context) {
	key := c.Param("key")
	if !model.ValidWalletTransferKey(key) {
		walletTipError(c, model.ErrWalletTipInvalid, nil)
		return
	}
	defer lockWalletTipPayer(c.GetInt("id"))()
	tip, err := model.FindWalletTip(c.GetInt("id"), key)
	if err == nil && (tip == nil || tip.IdempotencyKey != key) {
		err = model.ErrWalletTipNotFound
	}
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	answerWalletTip(c, tip, true)
}

// ListWalletTips lists the account's own sent or received tips. It works while
// tipping is switched off.
func ListWalletTips(c *gin.Context) {
	direction := c.DefaultQuery("direction", "sent")
	limit, err := strconv.Atoi(c.DefaultQuery("limit", strconv.Itoa(walletTipPageDefault)))
	if err != nil || limit < 1 || limit > walletTipPageMax || (direction != "sent" && direction != "received") {
		walletTipError(c, model.ErrWalletTipInvalid, nil)
		return
	}
	tips, next, err := model.ListWalletTips(c.GetInt("id"), direction == "received", c.Query("cursor"), limit)
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	items := make([]any, 0, len(tips))
	for i := range tips {
		if direction == "received" {
			items = append(items, viewReceivedWalletTip(&tips[i]))
		} else {
			items = append(items, viewSentWalletTip(&tips[i]))
		}
	}
	var cursor any
	if next != "" {
		cursor = next
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": gin.H{"items": items, "next_cursor": cursor}})
}

func recordWalletTipAudit(c *gin.Context, action string, params model.AuditFields, failure string) {
	if failure != "" {
		params["failure_reason"] = failure
	}
	model.RecordOperationAuditLog(c.GetInt("id"), c.GetInt("role"), "Wallet tip administration", c.ClientIP(), action, params,
		auditOperatorInfo(c), &model.AuditRequestInfo{
			Method: c.Request.Method, Route: c.FullPath(), Path: c.FullPath(), Status: c.Writer.Status(), Success: failure == "",
		}, c)
	markAuditLogged(c)
}

// ReverseWalletTip gives a tip back as far as the author's balance reaches.
//
//	{"reason": "…"}   1 to 200 characters
func ReverseWalletTip(c *gin.Context) {
	tipId := c.Param("tip_id")
	params := model.AuditFields{"tip_id": common.LocalLogPreview(tipId)}
	failure := ""
	defer func() { recordWalletTipAudit(c, "matcha_wallet_tip.reverse", params, failure) }()
	var request struct {
		Reason string `json:"reason"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, walletTipMaxBody)
	err := common.DecodeJsonBody(c.Request.Body, &request)
	reason := strings.TrimSpace(request.Reason)
	if err != nil || reason == "" || !utf8.ValidString(reason) || utf8.RuneCountInString(reason) > walletTipMaxReasonRune {
		failure = walletTipError(c, model.ErrWalletTipInvalid, nil)
		return
	}
	params["reason"] = reason
	tip, err := model.ReverseWalletTip(tipId, c.GetInt("id"), c.GetInt("role"), reason)
	if err != nil {
		failure = walletTipError(c, err, nil)
		return
	}
	params["quota"], params["reversed_quota"] = tip.Quota, tip.ReversedQuota
	common.ApiSuccess(c, gin.H{
		"tip_id": tip.TipId, "status": tip.Status, "quota": tip.Quota, "reversed_quota": tip.ReversedQuota,
		"payer_id": tip.PayerId, "payee_id": tip.PayeeId, "reversed_at": tip.ReversedAt,
	})
}

// FreezeWalletTips stops or allows an account's sending and receiving.
//
//	{"user_id": 7, "send": true, "receive": true}   true = frozen
func FreezeWalletTips(c *gin.Context) {
	params := model.AuditFields{}
	failure := ""
	defer func() { recordWalletTipAudit(c, "matcha_wallet_tip.freeze", params, failure) }()
	var request struct {
		UserId  int   `json:"user_id"`
		Send    *bool `json:"send"`
		Receive *bool `json:"receive"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, walletTipMaxBody)
	if err := common.DecodeJsonBody(c.Request.Body, &request); err != nil || request.UserId <= 0 || (request.Send == nil && request.Receive == nil) {
		failure = walletTipError(c, model.ErrWalletTipInvalid, nil)
		return
	}
	params["target_user_id"] = request.UserId
	row, err := model.SetWalletTipFreeze(request.UserId, c.GetInt("role"), request.Send, request.Receive)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			failure = "user_not_found"
			walletTipFail(c, walletTipCodeNotFound, "没有这个账号", nil)
			return
		}
		failure = walletTipError(c, err, nil)
		return
	}
	params["send_frozen"], params["receive_frozen"] = row.TipSendFrozen, row.TipReceiveFrozen
	common.ApiSuccess(c, gin.H{
		"user_id": row.UserId, "public_id": row.PublicId, "send_frozen": row.TipSendFrozen, "receive_frozen": row.TipReceiveFrozen,
	})
}

// GetWalletTipSummary gives totals and the hourly reconciliation. Without
// usable options the hard limits stand in for the over-limit check.
func GetWalletTipSummary(c *gin.Context) {
	options, ok := operation_setting.GetMatchaWalletTipSetting().Limits()
	if !ok {
		options = operation_setting.MatchaWalletTipHardLimits
	}
	limits, ok := walletTipLimits(options)
	if !ok {
		walletTipFail(c, walletTipCodeFailed, "站点的额度单位不是整数，无法对账", nil)
		return
	}
	summary, err := model.SummarizeWalletTips(limits)
	if err != nil {
		walletTipError(c, err, nil)
		return
	}
	_, on := activeWalletTipLimits()
	common.ApiSuccess(c, gin.H{"enabled": on, "summary": summary})
}
