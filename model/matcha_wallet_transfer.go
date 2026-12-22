package model

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Fork (抹茶公益站): wallet transfer-out ("站点余额换相机积分").
//
// A transfer debits the user's wallet and writes one MatchaWalletTransfer row
// in a single transaction. The destination (Matcha Camera) credits the user
// only against a receipt signed by the site, and refuses a transfer id it has
// already credited. Rules enforced here, under the user's row lock:
//
//   - the balance covers the amount;
//   - the amount fits what the user paid for: credited quota of successful
//     paid top-ups minus everything already transferred out and minus what
//     tips take off (walletTransferTipDeductionTx, 0 without tips);
//   - the amount fits the per-account daily limit (Asia/Shanghai day);
//   - (user_id, idempotency_key) is unique, so a retried request returns the
//     first transfer instead of debiting twice.
//
// Every row is a completed transfer: rows are only written in the debiting
// transaction, so a failed or rolled-back attempt leaves no trace.

const (
	WalletTransferStatusSuccess = "success"

	walletTransferIdPrefix = "wt_"

	// WalletTransferMaxQuota bounds a single transfer independently of the
	// options (also keeps every sum far from integer overflow).
	WalletTransferMaxQuota = 1_000_000_000
)

var walletTransferKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

var (
	ErrWalletTransferUnavailable        = errors.New("wallet transfer unavailable")
	ErrWalletTransferInvalid            = errors.New("invalid wallet transfer request")
	ErrWalletTransferInsufficient       = errors.New("insufficient balance")
	ErrWalletTransferExceedsPaid        = errors.New("amount exceeds what can be transferred")
	ErrWalletTransferDailyLimit         = errors.New("daily transfer limit reached")
	ErrWalletTransferIdempotencyKeyUsed = errors.New("idempotency key already used with different parameters")
	ErrWalletTransferUserUnavailable    = errors.New("user unavailable")
)

// walletTransferDayZone is the zone whose midnight resets the daily limit.
var walletTransferDayZone = time.FixedZone("UTC+8", 8*60*60)

// MatchaWalletTransfer is one completed transfer out of a user's wallet.
type MatchaWalletTransfer struct {
	Id             int    `json:"id"`
	TransferId     string `json:"transfer_id" gorm:"type:varchar(64);uniqueIndex"`
	UserId         int    `json:"user_id" gorm:"uniqueIndex:idx_matcha_wt_user_key,priority:1;index:idx_matcha_wt_user_created,priority:1"`
	IdempotencyKey string `json:"idempotency_key" gorm:"type:varchar(64);uniqueIndex:idx_matcha_wt_user_key,priority:2"`
	Destination    string `json:"destination" gorm:"type:varchar(32)"`
	Quota          int    `json:"quota"`
	QuotaPerUnit   int    `json:"quota_per_unit"`
	Status         string `json:"status" gorm:"type:varchar(16);default:'success'"`
	BalanceBefore  int    `json:"balance_before"`
	CreatedAt      int64  `json:"created_at" gorm:"index:idx_matcha_wt_user_created,priority:2"`
}

func (MatchaWalletTransfer) TableName() string {
	return "matcha_wallet_transfers"
}

// WalletTransferLimits is what the caller allows for this request.
type WalletTransferLimits struct {
	DailyLimitQuota int
}

// WalletTransferQuotaPerUnit is the quota of one USD as an integer.
func WalletTransferQuotaPerUnit() int {
	return int(common.QuotaPerUnit)
}

// ValidWalletTransferKey reports whether key is an acceptable idempotency key.
func ValidWalletTransferKey(key string) bool {
	return walletTransferKeyPattern.MatchString(key)
}

func walletTransferDayStart(ts int64) int64 {
	t := time.Unix(ts, 0).In(walletTransferDayZone)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, walletTransferDayZone).Unix()
}

func newWalletTransferId() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return walletTransferIdPrefix + hex.EncodeToString(b[:]), nil
}

// walletTransferLegacyRowMaxUSD bounds a successful top-up row that has no
// payment provider: such rows are legacy Epay orders (Amount in USD), but an
// old Creem row (Amount in quota) would otherwise count as millions of USD.
// A row above this bound counts as nothing.
const walletTransferLegacyRowMaxUSD = 10_000

// walletTransferPaidQuotaTx is the quota the user actually paid for with
// successful top-ups, per order and per provider:
//
//   - Stripe: min(Money (USD after the group ratio) × QuotaPerUnit,
//     stripePaidQuota), because a preset discount lowers only the charge;
//   - Creem: Amount is already quota;
//   - Epay: min(Amount (USD) × QuotaPerUnit, epayPaidQuota) – the same
//     paid-money basis as the invitation rebate, so a discounted order (pay
//     ¥63 for $10 at ¥7/$1) counts as $9, not $10;
//   - legacy rows without a provider: as Epay, and nothing when Amount is
//     above walletTransferLegacyRowMaxUSD;
//   - Waffo, Waffo Pancake: Amount (USD) × QuotaPerUnit.
//
// An order with CreditQuota was credited exactly that; it takes the place of
// the credited quota computed above (Amount can then be 0). Older orders have
// none.
//
// epayPaidQuota is 0 when it cannot be computed (no price configured, or no
// money recorded), so such an order counts as nothing.
//
// Not counted, because they never write a successful TopUp row with an
// amount: redemption codes, check-in, invitation rewards and rebates
// (aff_transfer), administrator quota changes, the trial pack's bonus (its
// TopUp.Amount is the paid part only) and subscriptions (their TopUp rows have
// Amount 0 and add no wallet quota). Balance-paid rows count as nothing.
func walletTransferPaidQuotaTx(tx *gorm.DB, userId int) (decimal.Decimal, error) {
	type row struct {
		PaymentProvider string
		Amount          int64
		Money           float64
		CreditQuota     *int
		CheckoutMoney   *float64
	}
	var rows []row
	err := tx.Model(&TopUp{}).
		Select("payment_provider, amount, money, credit_quota, checkout_money").
		Where("user_id = ? AND status = ?", userId, common.TopUpStatusSuccess).
		Scan(&rows).Error
	if err != nil {
		return decimal.Zero, err
	}
	perUnit := decimal.NewFromFloat(common.QuotaPerUnit)
	total := decimal.Zero
	for _, r := range rows {
		credited := func(legacy decimal.Decimal) decimal.Decimal {
			if r.CreditQuota != nil {
				return decimal.NewFromInt(int64(*r.CreditQuota))
			}
			return legacy
		}
		order := TopUp{Money: r.Money, CheckoutMoney: r.CheckoutMoney}
		var q decimal.Decimal
		switch r.PaymentProvider {
		case PaymentProviderStripe:
			q = walletTransferPaidPart(credited(decimal.NewFromFloat(r.Money).Mul(perUnit)), &order, stripePaidQuota)
		case PaymentProviderCreem:
			q = credited(decimal.NewFromInt(r.Amount))
		case PaymentProviderBalance:
			q = decimal.Zero
		case PaymentProviderEpay:
			q = walletTransferPaidPart(credited(decimal.NewFromInt(r.Amount).Mul(perUnit)), &order, epayPaidQuota)
		case "":
			if r.Amount <= walletTransferLegacyRowMaxUSD {
				q = walletTransferPaidPart(decimal.NewFromInt(r.Amount).Mul(perUnit), &order, epayPaidQuota)
			}
		default:
			q = credited(decimal.NewFromInt(r.Amount).Mul(perUnit))
		}
		if q.IsPositive() {
			total = total.Add(q.Floor())
		}
	}
	return total, nil
}

// walletTransferPaidPart is min(credited quota, what paidQuota makes of the
// money paid) for one order.
func walletTransferPaidPart(credited decimal.Decimal, order *TopUp, paidQuota func(*TopUp, int) int) decimal.Decimal {
	if !credited.IsPositive() {
		return decimal.Zero
	}
	credited = decimal.Min(credited.Floor(), decimal.NewFromInt(common.MaxWalletQuota))
	return decimal.NewFromInt(int64(paidQuota(order, int(credited.IntPart()))))
}

func walletTransferSumTx(tx *gorm.DB, userId int, since int64) (int64, error) {
	var sum int64
	q := tx.Model(&MatchaWalletTransfer{}).
		Select("COALESCE(SUM(quota), 0)").
		Where("user_id = ? AND status = ?", userId, WalletTransferStatusSuccess)
	if since > 0 {
		q = q.Where("created_at >= ?", since)
	}
	err := q.Scan(&sum).Error
	return sum, err
}

// WalletTransferAllowance is what one account may transfer right now.
type WalletTransferAllowance struct {
	Balance        int   `json:"balance"`
	PaidQuota      int64 `json:"paid_quota"`
	Transferred    int64 `json:"transferred"`
	TransferredDay int64 `json:"transferred_today"`
	// TipDeduction is 0 for an account without tips (matcha_wallet_tip.go).
	TipDeduction int64 `json:"tip_deduction"`
	Available    int64 `json:"available"`
}

func walletTransferAllowanceTx(tx *gorm.DB, userId int, balance int, dailyLimitQuota int, now int64) (WalletTransferAllowance, error) {
	a := WalletTransferAllowance{Balance: balance}
	paid, err := walletTransferPaidQuotaTx(tx, userId)
	if err != nil {
		return a, err
	}
	if paid.GreaterThan(decimal.NewFromInt(int64(common.MaxWalletQuota) * 1000)) {
		paid = decimal.NewFromInt(int64(common.MaxWalletQuota) * 1000)
	}
	a.PaidQuota = paid.IntPart()
	if a.Transferred, err = walletTransferSumTx(tx, userId, 0); err != nil {
		return a, err
	}
	if a.TransferredDay, err = walletTransferSumTx(tx, userId, walletTransferDayStart(now)); err != nil {
		return a, err
	}
	if a.TipDeduction, err = walletTransferTipDeductionTx(tx, userId); err != nil {
		return a, err
	}
	a.Available = min(int64(balance), a.PaidQuota-a.Transferred-a.TipDeduction, int64(dailyLimitQuota)-a.TransferredDay)
	if a.Available < 0 {
		a.Available = 0
	}
	return a, nil
}

// GetWalletTransferAllowance reports the account's current allowance without
// changing anything.
func GetWalletTransferAllowance(userId int, limits WalletTransferLimits) (WalletTransferAllowance, error) {
	if !walletTransferModeSupported() {
		return WalletTransferAllowance{}, ErrWalletTransferUnavailable
	}
	var user User
	if err := DB.Select("id", "quota").Where("id = ?", userId).First(&user).Error; err != nil {
		return WalletTransferAllowance{}, err
	}
	return walletTransferAllowanceTx(DB, userId, user.Quota, limits.DailyLimitQuota, common.GetTimestamp())
}

// FindWalletTransfer returns the user's transfer with this idempotency key, or
// nil when there is none.
func FindWalletTransfer(userId int, key string) (*MatchaWalletTransfer, error) {
	var rows []MatchaWalletTransfer
	if err := DB.Where("user_id = ? AND idempotency_key = ?", userId, key).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

func sameWalletTransferRequest(t *MatchaWalletTransfer, quota int, destination string) bool {
	return t.Quota == quota && t.Destination == destination
}

// ReplayWalletTransfer returns the transfer an earlier request with this key
// made, nil when there is none, or ErrWalletTransferIdempotencyKeyUsed when
// that request was for another amount or destination.
func ReplayWalletTransfer(userId int, key string, quota int, destination string) (*MatchaWalletTransfer, error) {
	existing, err := FindWalletTransfer(userId, key)
	if err != nil || existing == nil {
		return nil, err
	}
	if !sameWalletTransferRequest(existing, quota, destination) {
		return nil, ErrWalletTransferIdempotencyKeyUsed
	}
	return existing, nil
}

// walletTransferTestHookAfterDebit, when set by tests, runs inside the
// transaction after the balance was debited; an error rolls everything back.
var walletTransferTestHookAfterDebit func(tx *gorm.DB) error

// walletTransferCheck applies the balance, paid-total and daily-limit rules.
func walletTransferCheck(quota int, balance int, allowance WalletTransferAllowance, limits WalletTransferLimits) error {
	switch {
	case quota > balance:
		return ErrWalletTransferInsufficient
	case int64(quota) > allowance.PaidQuota-allowance.Transferred-allowance.TipDeduction:
		return ErrWalletTransferExceedsPaid
	case int64(quota) > int64(limits.DailyLimitQuota)-allowance.TransferredDay:
		return ErrWalletTransferDailyLimit
	}
	return nil
}

// walletTransferModeSupported reports whether the database balance is the
// truth a transfer can debit against.
//
//   - Batch-update mode: spending reaches the database late (and is briefly
//     invisible while a flush is in progress).
//   - Redis: relay requests authorize against the cached balance, which can
//     still show quota a transfer already took out of the database (a reader
//     that loaded the balance before the transfer committed writes it back to
//     the cache afterwards; review/recheck 2026-12-05, S-1). Then the
//     transferred quota can be spent a second time.
//
// In either mode the feature is off: no record, no cache access, no debit.
func walletTransferModeSupported() bool {
	return !common.BatchUpdateEnabled && !common.RedisEnabled
}

// CreateWalletTransferOut debits quota from the user and records the
// transfer, or returns the earlier transfer made with the same idempotency key
// (replayed = true, nothing debited). The caller has already checked that the
// feature is on, the signing key is loaded and the destination is allowed, and
// keeps the account's model requests out meanwhile.
func CreateWalletTransferOut(userId int, quota int, destination string, key string, limits WalletTransferLimits) (transfer *MatchaWalletTransfer, replayed bool, err error) {
	if userId <= 0 || quota <= 0 || quota > WalletTransferMaxQuota || destination == "" ||
		!ValidWalletTransferKey(key) || limits.DailyLimitQuota <= 0 {
		return nil, false, ErrWalletTransferInvalid
	}
	// Batch-update mode or Redis: refuse outright (walletTransferModeSupported).
	if !walletTransferModeSupported() {
		return nil, false, ErrWalletTransferUnavailable
	}
	// Fast path for retries: no lock, no debit.
	if existing, err := ReplayWalletTransfer(userId, key, quota, destination); err != nil || existing != nil {
		return existing, existing != nil, err
	}
	transferId, err := newWalletTransferId()
	if err != nil {
		return nil, false, err
	}

	var result MatchaWalletTransfer
	err = DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id", "quota", "status").Where("id = ?", userId).First(&user).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWalletTransferUserUnavailable
			}
			return err
		}
		if user.Status != common.UserStatusEnabled {
			return ErrWalletTransferUserUnavailable
		}
		// Re-check the key under the lock: a concurrent request with the same
		// key that committed first wins, this one becomes a replay.
		var dup []MatchaWalletTransfer
		if err := tx.Where("user_id = ? AND idempotency_key = ?", userId, key).Limit(1).Find(&dup).Error; err != nil {
			return err
		}
		if len(dup) > 0 {
			result = dup[0]
			replayed = true
			return nil
		}
		now := common.GetTimestamp()
		allowance, err := walletTransferAllowanceTx(tx, userId, user.Quota, limits.DailyLimitQuota, now)
		if err != nil {
			return err
		}
		if err := walletTransferCheck(quota, user.Quota, allowance, limits); err != nil {
			return err
		}
		// The predicate keeps the balance non-negative even if every check
		// above were wrong.
		res := tx.Model(&User{}).
			Where("id = ? AND quota >= ?", userId, quota).
			Update("quota", gorm.Expr("quota - ?", quota))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrWalletTransferInsufficient
		}
		if walletTransferTestHookAfterDebit != nil {
			if err := walletTransferTestHookAfterDebit(tx); err != nil {
				return err
			}
		}
		result = MatchaWalletTransfer{
			TransferId:     transferId,
			UserId:         userId,
			IdempotencyKey: key,
			Destination:    destination,
			Quota:          quota,
			QuotaPerUnit:   WalletTransferQuotaPerUnit(),
			Status:         WalletTransferStatusSuccess,
			BalanceBefore:  user.Quota,
			CreatedAt:      now,
		}
		return tx.Create(&result).Error
	})
	if err != nil || replayed {
		if err != nil {
			// A unique-index conflict means a concurrent request with the same
			// key committed first (MySQL/PostgreSQL without a shared lock
			// order, or a retry racing the first attempt). Report it as that
			// request's replay.
			if existing, ferr := FindWalletTransfer(userId, key); ferr == nil && existing != nil {
				if !sameWalletTransferRequest(existing, quota, destination) {
					return nil, false, ErrWalletTransferIdempotencyKeyUsed
				}
				return existing, true, nil
			}
			return nil, false, err
		}
		if !sameWalletTransferRequest(&result, quota, destination) {
			return nil, false, ErrWalletTransferIdempotencyKeyUsed
		}
		return &result, true, nil
	}

	common.SysLog(common.LogText("Wallet transfer out transfer_id=%s user_id=%d destination=%s quota=%d", result.TransferId, userId, destination, quota))
	RecordLog(userId, LogTypeManage, common.NewMessage(
		"Transferred {{quota}} to {{destination}} (transfer {{transfer_id}})",
		map[string]any{
			"quota":       logger.FormatQuota(quota),
			"destination": walletTransferDestinationLabel(destination),
			"transfer_id": result.TransferId,
		},
	))
	return &result, false, nil
}

func walletTransferDestinationLabel(destination string) string {
	if destination == "matcha-camera" {
		return "Matcha Camera"
	}
	return destination
}
