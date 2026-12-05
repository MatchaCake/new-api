package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
)

// Fork (抹茶公益站): wallet transfer-out. See model/matcha_wallet_transfer.go
// for the money rules and docs/matcha/wallet-transfer.md for the contract.
//
//	POST /api/user/self/wallet/transfer-out
//	     {"quota": <int>, "destination": "matcha-camera", "idempotency_key": "<16-64 [A-Za-z0-9_-]>"}
//	GET  /api/user/self/wallet/transfers/:idempotency_key
//
// Both answer HTTP 200 with {"success", "message", "code", "data"}. While the
// feature is off (option off, invalid options, or no signing key) both answer
// code wallet_transfer_disabled before reading the request body, and nothing
// is written. With Redis both endpoints answer that whatever the option says;
// in batch-update mode the transfer endpoint does.

const (
	walletTransferCodeDisabled         = "wallet_transfer_disabled"
	walletTransferCodeInvalid          = "wallet_transfer_invalid_request"
	walletTransferCodeDestination      = "wallet_transfer_destination_not_allowed"
	walletTransferCodeInsufficient     = "wallet_transfer_insufficient_balance"
	walletTransferCodeExceedsPaid      = "wallet_transfer_exceeds_paid"
	walletTransferCodeDailyLimit       = "wallet_transfer_daily_limit"
	walletTransferCodeIdempotencyReuse = "wallet_transfer_idempotency_conflict"
	walletTransferCodeNotFound         = "wallet_transfer_not_found"
	walletTransferCodeFailed           = "wallet_transfer_failed"

	walletTransferMaxBody = 4 << 10
)

type walletTransferRequest struct {
	Quota          int64  `json:"quota"`
	Destination    string `json:"destination"`
	IdempotencyKey string `json:"idempotency_key"`
}

func walletTransferFail(c *gin.Context, code string, message string, data any) {
	c.JSON(http.StatusOK, gin.H{"success": false, "message": message, "code": code, "data": data})
}

// walletTransferEnabled is the single gate for both endpoints.
func walletTransferEnabled() (operation_setting.MatchaWalletTransferSetting, bool) {
	s := operation_setting.GetMatchaWalletTransferSetting()
	// Batch-update mode delays debits reaching the database, and with Redis
	// relay requests spend from a cached balance a transfer cannot keep
	// right; transfers stay off in both (the model refuses too).
	return s, s.Active() && model.WalletTransferSigningReady() && !common.BatchUpdateEnabled && !common.RedisEnabled
}

func walletTransferDailyLimitQuota(s operation_setting.MatchaWalletTransferSetting) int {
	return s.DailyLimit * model.WalletTransferQuotaPerUnit()
}

func walletTransferResponse(c *gin.Context, t *model.MatchaWalletTransfer, replayed bool) {
	receipt, signature, err := model.SignWalletTransfer(t)
	if err != nil {
		// The debit is committed; the receipt can be fetched again with the
		// query endpoint once signing works.
		logger.LogError(c.Request.Context(), common.LogText("wallet transfer receipt signing failed transfer_id=%s: %s", t.TransferId, err.Error()))
		walletTransferFail(c, walletTransferCodeFailed, "receipt unavailable, query this idempotency key again", nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"transfer_id":     t.TransferId,
			"idempotency_key": t.IdempotencyKey,
			"destination":     t.Destination,
			"quota":           t.Quota,
			"quota_per_unit":  t.QuotaPerUnit,
			"created_at":      t.CreatedAt,
			"replayed":        replayed,
			"receipt":         receipt,
			"signature":       signature,
		},
	})
}

// WalletTransferOut debits the signed-in user's wallet and returns a signed
// receipt for the destination.
func WalletTransferOut(c *gin.Context) {
	setting, ok := walletTransferEnabled()
	if !ok {
		walletTransferFail(c, walletTransferCodeDisabled, "wallet transfer is not available", nil)
		return
	}
	userId := c.GetInt("id")
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, walletTransferMaxBody+1))
	if err != nil || len(body) > walletTransferMaxBody {
		walletTransferFail(c, walletTransferCodeInvalid, "invalid request", nil)
		return
	}
	var req walletTransferRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		walletTransferFail(c, walletTransferCodeInvalid, "invalid request", nil)
		return
	}
	// A plain int64 field: JSON strings ("100") and fractions are refused.
	quota64 := req.Quota
	if quota64 <= 0 || quota64 > model.WalletTransferMaxQuota {
		walletTransferFail(c, walletTransferCodeInvalid, "quota must be a positive integer", nil)
		return
	}
	if !model.ValidWalletTransferKey(req.IdempotencyKey) {
		walletTransferFail(c, walletTransferCodeInvalid, "idempotency_key must be 16-64 characters of A-Z a-z 0-9 _ -", nil)
		return
	}
	if !setting.AllowsDestination(req.Destination) {
		walletTransferFail(c, walletTransferCodeDestination, "destination not allowed", nil)
		return
	}
	limits := model.WalletTransferLimits{DailyLimitQuota: walletTransferDailyLimitQuota(setting)}
	transfer, replayed, err := model.CreateWalletTransferOut(userId, int(quota64), req.Destination, req.IdempotencyKey, limits)
	if err != nil {
		code := walletTransferCodeFailed
		message := "transfer failed"
		switch {
		case errors.Is(err, model.ErrWalletTransferInvalid):
			code, message = walletTransferCodeInvalid, "invalid request"
		case errors.Is(err, model.ErrWalletTransferIdempotencyKeyUsed):
			code, message = walletTransferCodeIdempotencyReuse, "idempotency_key was already used for a different transfer"
		case errors.Is(err, model.ErrWalletTransferInsufficient):
			code, message = walletTransferCodeInsufficient, "insufficient balance"
		case errors.Is(err, model.ErrWalletTransferExceedsPaid):
			code, message = walletTransferCodeExceedsPaid, "only quota bought with a paid top-up can be transferred"
		case errors.Is(err, model.ErrWalletTransferDailyLimit):
			code, message = walletTransferCodeDailyLimit, "daily transfer limit reached"
		case errors.Is(err, model.ErrWalletTransferUserUnavailable):
			code, message = walletTransferCodeFailed, "account unavailable"
		default:
			logger.LogError(c.Request.Context(), common.LogText("wallet transfer failed user_id=%d: %s", userId, err.Error()))
		}
		var data any
		if code == walletTransferCodeInsufficient || code == walletTransferCodeExceedsPaid || code == walletTransferCodeDailyLimit {
			if a, aerr := model.GetWalletTransferAllowance(userId, limits); aerr == nil {
				data = gin.H{"available_quota": a.Available, "quota_per_unit": model.WalletTransferQuotaPerUnit()}
			}
		}
		walletTransferFail(c, code, message, data)
		return
	}
	walletTransferResponse(c, transfer, replayed)
}

// GetWalletTransfer returns the signed-in user's transfer made with the given
// idempotency key, so a caller that timed out can learn whether it happened.
// Transfers made before the feature was switched off stay readable while the
// signing key is configured. With Redis the feature is unavailable, this
// endpoint included.
func GetWalletTransfer(c *gin.Context) {
	setting := operation_setting.GetMatchaWalletTransferSetting()
	if !model.WalletTransferSigningReady() || common.RedisEnabled {
		walletTransferFail(c, walletTransferCodeDisabled, "wallet transfer is not available", nil)
		return
	}
	key := c.Param("idempotency_key")
	if !model.ValidWalletTransferKey(key) {
		if !setting.Active() {
			walletTransferFail(c, walletTransferCodeDisabled, "wallet transfer is not available", nil)
			return
		}
		walletTransferFail(c, walletTransferCodeInvalid, "invalid idempotency_key", nil)
		return
	}
	transfer, err := model.FindWalletTransfer(c.GetInt("id"), key)
	if err != nil {
		if !setting.Active() {
			// Not migrated or not in use: behave like the feature is absent.
			walletTransferFail(c, walletTransferCodeDisabled, "wallet transfer is not available", nil)
			return
		}
		logger.LogError(c.Request.Context(), common.LogText("wallet transfer lookup failed: %s", err.Error()))
		walletTransferFail(c, walletTransferCodeFailed, "lookup failed", nil)
		return
	}
	if transfer == nil {
		if !setting.Active() {
			walletTransferFail(c, walletTransferCodeDisabled, "wallet transfer is not available", nil)
			return
		}
		walletTransferFail(c, walletTransferCodeNotFound, "no transfer with this idempotency_key", nil)
		return
	}
	walletTransferResponse(c, transfer, true)
}
