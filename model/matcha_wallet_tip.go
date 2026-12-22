package model

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Fork (抹茶公益站): tips from one account's balance to the author of a public
// desk pet ("打赏"). Contract, options and operator steps are in
// docs/matcha/wallet-tip.md.
//
// A tip debits the payer, credits the payee and writes one MatchaWalletTip row
// in a single transaction that holds both user rows locked. What may be tipped
// is only money the payer paid in and has not spent since:
//
//	min(balance, paid top-ups − used − spent on subscriptions − transferred out − tipped)
//
// Free quota (check-in, rebates, redemption codes, the trial pack's bonus,
// administrator changes, received tips) raises the balance but none of the
// other terms, so it can never leave the account this way.

const (
	WalletTipStatusSuccess  = "success"
	WalletTipStatusReversed = "reversed"

	// WalletTipPairDailyMax is how often one account may tip the same author
	// per day.
	WalletTipPairDailyMax = 3

	walletTipIdPrefix     = "tip_"
	walletTipMonthSeconds = 30 * 24 * 60 * 60
)

var (
	ErrWalletTipUnavailable       = errors.New("tipping unavailable")
	ErrWalletTipInvalid           = errors.New("invalid tip request")
	ErrWalletTipVoucher           = errors.New("tip voucher invalid")
	ErrWalletTipVoucherUsed       = errors.New("tip voucher already used")
	ErrWalletTipSelf              = errors.New("cannot tip yourself")
	ErrWalletTipAmount            = errors.New("tip amount out of range")
	ErrWalletTipInsufficient      = errors.New("insufficient balance")
	ErrWalletTipExceedsPaid       = errors.New("amount exceeds paid and unspent quota")
	ErrWalletTipDailyLimit        = errors.New("daily tip limit reached")
	ErrWalletTipPairLimit         = errors.New("daily number of tips to this author reached")
	ErrWalletTipMonthlyLimit      = errors.New("30-day tip limit reached")
	ErrWalletTipPayeeLimit        = errors.New("author reached the daily limit")
	ErrWalletTipPayeeUnavailable  = errors.New("author cannot receive tips")
	ErrWalletTipPayerUnavailable  = errors.New("payer unavailable")
	ErrWalletTipFrozen            = errors.New("tipping frozen for this account")
	ErrWalletTipIdempotency       = errors.New("idempotency key already used with different parameters")
	ErrWalletTipNotFound          = errors.New("tip not found")
	ErrWalletTipAlreadyReversed   = errors.New("tip already reversed")
	ErrWalletTipNothingToReverse  = errors.New("payee has no balance to take back")
	ErrWalletTipOperatorForbidden = errors.New("operator does not outrank both accounts")
)

// MatchaWalletTip is one completed tip. It has no JSON form on purpose: what
// the payer, the payee and an administrator may see differs.
type MatchaWalletTip struct {
	Id                 int
	TipId              string `gorm:"type:varchar(32);not null;uniqueIndex"`
	PayerId            int    `gorm:"uniqueIndex:idx_matcha_tip_payer_key,priority:1;index:idx_matcha_tip_payer_created,priority:1"`
	PayeeId            int    `gorm:"index:idx_matcha_tip_payee_created,priority:1"`
	IdempotencyKey     string `gorm:"type:varchar(64);not null;uniqueIndex:idx_matcha_tip_payer_key,priority:2"`
	VoucherJti         string `gorm:"type:varchar(80);not null;uniqueIndex"`
	Quota              int
	QuotaPerUnit       int
	PetId              string `gorm:"type:varchar(32)"`
	PetVersion         int
	PetName            string `gorm:"type:varchar(64)"`
	AuthorName         string `gorm:"type:varchar(64)"`
	PayerBalanceBefore int
	PayeeBalanceBefore int
	Status             string `gorm:"type:varchar(16)"`
	ReversedQuota      int
	ReversedAt         int64
	ReversedBy         int
	ReverseReason      string `gorm:"type:varchar(255)"`
	CreatedAt          int64  `gorm:"index:idx_matcha_tip_payer_created,priority:2;index:idx_matcha_tip_payee_created,priority:2"`
}

func (MatchaWalletTip) TableName() string {
	return "matcha_wallet_tips"
}

// WalletTipLimits are the limits of one request, in quota.
type WalletTipLimits struct {
	MinQuota, MaxQuota                        int64
	DailyQuota, MonthlyQuota, PayeeDailyQuota int64
	PaidHoldSeconds                           int64
}

// WalletTipModeSupported reports whether the database balance is the truth a
// tip can move. Same reasons as walletTransferModeSupported.
func WalletTipModeSupported() bool {
	return walletTransferModeSupported()
}

func newWalletTipId() (string, error) {
	return newMatchaId(walletTipIdPrefix, 20)
}

// --- what an account may give away ---

// matchaQuotaSum adds up a quota expression over rows of tx.
func matchaQuotaSum(tx *gorm.DB, expression string) (int64, error) {
	var sum int64
	err := tx.Select("COALESCE(SUM(" + expression + "), 0)").Scan(&sum).Error
	return sum, err
}

// walletTipNetSentTx is what the account tipped, less what was given back.
func walletTipNetSentTx(tx *gorm.DB, userId int) (int64, error) {
	return matchaQuotaSum(tx.Model(&MatchaWalletTip{}).Where("payer_id = ?", userId), "quota - reversed_quota")
}

// subscriptionBalanceSpentTx is the quota the account paid for subscriptions
// out of its balance. That money is spent, but no usage counter shows it.
func subscriptionBalanceSpentTx(tx *gorm.DB, userId int) (int64, error) {
	var orders []SubscriptionOrder
	err := tx.Select("money", "provider_payload").
		Where("user_id = ? AND payment_provider = ? AND status = ?", userId, PaymentProviderBalance, common.TopUpStatusSuccess).
		Find(&orders).Error
	if err != nil {
		return 0, err
	}
	var spent int64
	for _, order := range orders {
		charged, ok := strings.CutPrefix(order.ProviderPayload, "charged_quota=")
		quota, err := strconv.ParseInt(charged, 10, 64)
		if !ok || err != nil || quota < 0 || quota > common.MaxWalletQuota {
			// Not written by PurchaseSubscriptionWithBalance: price it again.
			priced, err := calcSubscriptionBalanceQuota(order.Money)
			if err != nil {
				return 0, err
			}
			quota = int64(priced)
		}
		spent += quota
	}
	return spent, nil
}

// matchaSpentAndTippedTx is everything that left the account's paid quota
// other than transfers out: usage, subscriptions and tips.
func matchaSpentAndTippedTx(tx *gorm.DB, userId int, usedQuota int) (int64, error) {
	subscriptions, err := subscriptionBalanceSpentTx(tx, userId)
	if err != nil {
		return 0, err
	}
	tipped, err := walletTipNetSentTx(tx, userId)
	if err != nil {
		return 0, err
	}
	// Refunds lower the usage counter; below zero it would add quota here.
	return int64(max(usedQuota, 0)) + subscriptions + tipped, nil
}

// walletTransferTipDeductionTx is what tips take off the amount an account may
// transfer out (matcha_wallet_transfer.go): nothing for an account without
// tips; what it tipped; and for an account that ever received a tip its whole
// spending as well, because otherwise a received tip could leave under the
// name of paid quota that is long spent. A tip taken back in full does not
// count as received.
func walletTransferTipDeductionTx(tx *gorm.DB, userId int) (int64, error) {
	var received []int
	if err := tx.Model(&MatchaWalletTip{}).Where("payee_id = ? AND quota > reversed_quota", userId).Limit(1).Pluck("id", &received).Error; err != nil {
		return 0, err
	}
	if len(received) == 0 {
		return walletTipNetSentTx(tx, userId)
	}
	var user User
	if err := tx.Select("id", "used_quota").Where("id = ?", userId).First(&user).Error; err != nil {
		return 0, err
	}
	return matchaSpentAndTippedTx(tx, userId, user.UsedQuota)
}

// WalletTipAllowance is what one account may tip right now.
type WalletTipAllowance struct {
	Balance int64
	// PaidLeft is paid quota past the holding time that is not spent, not
	// transferred and not tipped. It can be negative.
	PaidLeft       int64
	SentToday      int64
	SentLast30Days int64
	SendFrozen     bool
}

// Available is the balance that may be tipped, limits aside.
func (a WalletTipAllowance) Available() int64 {
	return max(0, min(a.Balance, a.PaidLeft))
}

func walletTipAllowanceTx(tx *gorm.DB, user *User, limits WalletTipLimits, now int64) (WalletTipAllowance, error) {
	a := WalletTipAllowance{Balance: int64(user.Quota)}
	// Every settlement stamps complete_time; success rows without it are from
	// before the column existed and go by their creation.
	paidBefore := now - limits.PaidHoldSeconds
	paid, err := walletTransferPaidQuotaTx(tx.Where(
		"((COALESCE(complete_time, 0) > 0 AND complete_time <= ?) OR (COALESCE(complete_time, 0) = 0 AND create_time <= ?))",
		paidBefore, paidBefore), user.Id)
	if err != nil {
		return a, err
	}
	spent, err := matchaSpentAndTippedTx(tx, user.Id, user.UsedQuota)
	if err != nil {
		return a, err
	}
	transferred, err := walletTransferSumTx(tx, user.Id, 0)
	if err != nil {
		return a, err
	}
	a.PaidLeft = decimal.Min(paid, decimal.NewFromInt(int64(common.MaxWalletQuota))).IntPart() - spent - transferred
	sent := func(since int64) (int64, error) {
		return matchaQuotaSum(tx.Model(&MatchaWalletTip{}).Where("payer_id = ? AND created_at >= ?", user.Id, since), "quota")
	}
	if a.SentToday, err = sent(walletTransferDayStart(now)); err != nil {
		return a, err
	}
	a.SentLast30Days, err = sent(now - walletTipMonthSeconds)
	return a, err
}

// GetWalletTipAllowance reports the account's allowance and changes nothing.
func GetWalletTipAllowance(userId int, limits WalletTipLimits) (WalletTipAllowance, error) {
	if !WalletTipModeSupported() {
		return WalletTipAllowance{}, ErrWalletTipUnavailable
	}
	var user User
	if err := DB.Select("id", "quota", "used_quota").Where("id = ?", userId).First(&user).Error; err != nil {
		return WalletTipAllowance{}, err
	}
	allowance, err := walletTipAllowanceTx(DB, &user, limits, common.GetTimestamp())
	if err != nil {
		return allowance, err
	}
	row, err := findMatchaPublicId(DB, userId)
	allowance.SendFrozen = row != nil && row.TipSendFrozen
	return allowance, err
}

// --- finding tips ---

// FindWalletTip returns the payer's tip with this idempotency key, or nil.
func FindWalletTip(payerId int, key string) (*MatchaWalletTip, error) {
	return findWalletTipTx(DB, payerId, key)
}

func findWalletTipTx(tx *gorm.DB, payerId int, key string) (*MatchaWalletTip, error) {
	var rows []MatchaWalletTip
	if err := tx.Where("payer_id = ? AND idempotency_key = ?", payerId, key).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// ReplayWalletTip returns the tip an earlier request with this key made, nil
// when there is none, or ErrWalletTipIdempotency when that request was for
// another amount, pet or author. voucher may have expired since.
func ReplayWalletTip(payerId int, key string, quota int, voucher string) (*MatchaWalletTip, error) {
	tip, err := FindWalletTip(payerId, key)
	if err != nil || tip == nil {
		return nil, err
	}
	claims, ok := peekWalletTipVoucher(voucher)
	if !ok {
		return nil, ErrWalletTipIdempotency
	}
	payee, err := findMatchaPublicId(DB, tip.PayeeId)
	if err != nil {
		return nil, err
	}
	if payee == nil || payee.PublicId != claims.Payee || !tip.sameRequest(key, quota, tip.PayeeId, claims.PetId) {
		return nil, ErrWalletTipIdempotency
	}
	return tip, nil
}

// sameRequest compares the key too: MySQL finds keys regardless of case.
func (t *MatchaWalletTip) sameRequest(key string, quota int, payeeId int, petId string) bool {
	return t.IdempotencyKey == key && t.Quota == quota && t.PayeeId == payeeId && t.PetId == petId
}

// --- making a tip ---

// WalletTipOrder is a checked request: ResolveWalletTipOrder made it from a
// verified voucher.
type WalletTipOrder struct {
	PayerId        int
	PayeeId        int
	Quota          int
	IdempotencyKey string
	Voucher        WalletTipVoucher
}

// ResolveWalletTipOrder matches a verified voucher with the signed-in account
// and looks up the author. The voucher must have been issued to this account.
func ResolveWalletTipOrder(payerId int, quota int, key string, voucher WalletTipVoucher) (WalletTipOrder, error) {
	var order WalletTipOrder
	if payerId <= 0 || quota <= 0 || quota > WalletTransferMaxQuota || !ValidWalletTransferKey(key) {
		return order, ErrWalletTipInvalid
	}
	payer, err := findMatchaPublicId(DB, payerId)
	if err != nil {
		return order, err
	}
	if payer == nil || payer.PublicId != voucher.Payer {
		return order, ErrWalletTipVoucher
	}
	if voucher.Payer == voucher.Payee {
		return order, ErrWalletTipSelf
	}
	var payees []MatchaPublicId
	if err := DB.Where("public_id = ?", voucher.Payee).Limit(1).Find(&payees).Error; err != nil {
		return order, err
	}
	if len(payees) == 0 || payees[0].UserId == payerId {
		return order, ErrWalletTipPayeeUnavailable
	}
	return WalletTipOrder{PayerId: payerId, PayeeId: payees[0].UserId, Quota: quota, IdempotencyKey: key, Voucher: voucher}, nil
}

// walletTipTestHook, when set by tests, runs inside the transaction after the
// named step; an error rolls everything back.
var walletTipTestHook func(step string) error

func walletTipStep(step string) error {
	if walletTipTestHook == nil {
		return nil
	}
	return walletTipTestHook(step)
}

// walletTipLockOrder is the order in which the two user rows are locked. It is
// the same in both directions, so accounts tipping each other cannot deadlock:
// lower id first, except that an invited account goes before its inviter, as
// in the settlement of a top-up (settleTopUpQuota). Call it before the
// transaction: on MySQL a read inside would fix the snapshot before the locks.
func walletTipLockOrder(a, b int) ([]int, error) {
	first, second := min(a, b), max(a, b)
	var invited int64
	if err := DB.Unscoped().Model(&User{}).Where("id = ? AND inviter_id = ?", second, first).Count(&invited).Error; err != nil {
		return nil, err
	}
	if invited > 0 {
		first, second = second, first
	}
	return []int{first, second}, nil
}

// walletTipTransaction runs fn in a transaction, and again when MySQL or
// PostgreSQL rolled it back to resolve a deadlock.
func walletTipTransaction(fn func(tx *gorm.DB) error) error {
	var err error
	for range 3 {
		err = DB.Transaction(fn)
		var mysqlErr *mysql.MySQLError
		var pgErr *pgconn.PgError
		if !(errors.As(err, &mysqlErr) && mysqlErr.Number == 1213) && !(errors.As(err, &pgErr) && pgErr.Code == "40P01") {
			return err
		}
	}
	return err
}

// lockWalletTipUsers locks the rows in the given order. A missing account is
// absent from the result.
func lockWalletTipUsers(tx *gorm.DB, order []int) (map[int]User, error) {
	users := make(map[int]User, 2)
	for _, id := range order {
		var user User
		err := lockForUpdate(tx).Select("id", "role", "status", "quota", "used_quota", "deleted_at").Where("id = ?", id).First(&user).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		users[id] = user
	}
	return users, nil
}

// moveWalletTipQuota takes quota from one balance and adds it to another. The
// predicates alone keep the first from going below zero and the second within
// the wallet limit; either both change or an error rolls both back.
func moveWalletTipQuota(tx *gorm.DB, from, to, quota int, short, full error) error {
	debit := tx.Model(&User{}).Where("id = ? AND quota >= ?", from, quota).Update("quota", gorm.Expr("quota - ?", quota))
	if debit.Error != nil {
		return debit.Error
	}
	if debit.RowsAffected != 1 {
		return short
	}
	if err := walletTipStep("debited"); err != nil {
		return err
	}
	credit := tx.Model(&User{}).Where("id = ? AND quota <= ?", to, common.MaxWalletQuota-quota).Update("quota", gorm.Expr("quota + ?", quota))
	if credit.Error != nil {
		return credit.Error
	}
	if credit.RowsAffected != 1 {
		return full
	}
	return walletTipStep("credited")
}

// CreateWalletTip moves the quota and records the tip, or returns the tip an
// earlier request with the same key made (replayed, nothing moved).
func CreateWalletTip(order WalletTipOrder, limits WalletTipLimits) (tip *MatchaWalletTip, replayed bool, err error) {
	if !WalletTipModeSupported() {
		return nil, false, ErrWalletTipUnavailable
	}
	if int64(order.Quota) < limits.MinQuota || int64(order.Quota) > limits.MaxQuota {
		return nil, false, ErrWalletTipAmount
	}
	tipId, err := newWalletTipId()
	if err != nil {
		return nil, false, err
	}
	lockOrder, err := walletTipLockOrder(order.PayerId, order.PayeeId)
	if err != nil {
		return nil, false, err
	}
	var result MatchaWalletTip
	err = walletTipTransaction(func(tx *gorm.DB) error {
		replayed = false
		users, err := lockWalletTipUsers(tx, lockOrder)
		if err != nil {
			return err
		}
		if err := walletTipStep("locked"); err != nil {
			return err
		}
		// Under the lock: a concurrent request with the same key that committed
		// first wins and this one becomes its replay.
		existing, err := findWalletTipTx(tx, order.PayerId, order.IdempotencyKey)
		if err != nil {
			return err
		}
		if existing != nil {
			result, replayed = *existing, true
			return nil
		}
		now := common.GetTimestamp()
		if err := checkWalletTipTx(tx, order, users, limits, now); err != nil {
			return err
		}
		if err := walletTipStep("checked"); err != nil {
			return err
		}
		if err := moveWalletTipQuota(tx, order.PayerId, order.PayeeId, order.Quota, ErrWalletTipInsufficient, ErrWalletTipPayeeUnavailable); err != nil {
			return err
		}
		result = MatchaWalletTip{
			TipId: tipId, PayerId: order.PayerId, PayeeId: order.PayeeId,
			IdempotencyKey: order.IdempotencyKey, VoucherJti: order.Voucher.Jti,
			Quota: order.Quota, QuotaPerUnit: WalletTransferQuotaPerUnit(),
			PetId: order.Voucher.PetId, PetVersion: order.Voucher.PetVersion,
			PetName: order.Voucher.PetName, AuthorName: order.Voucher.AuthorName,
			PayerBalanceBefore: users[order.PayerId].Quota, PayeeBalanceBefore: users[order.PayeeId].Quota,
			Status: WalletTipStatusSuccess, CreatedAt: now,
		}
		if err := tx.Create(&result).Error; err != nil {
			return err
		}
		return walletTipStep("recorded")
	})
	if err != nil {
		// A unique index can still refuse the row when the same request ran
		// twice, and a commit can succeed although its answer got lost; report
		// the tip that exists.
		existing, ferr := FindWalletTip(order.PayerId, order.IdempotencyKey)
		if ferr != nil || existing == nil {
			return nil, false, err
		}
		result, replayed = *existing, existing.TipId != tipId
	}
	if replayed {
		if !result.sameRequest(order.IdempotencyKey, order.Quota, order.PayeeId, order.Voucher.PetId) {
			return nil, false, ErrWalletTipIdempotency
		}
		return &result, true, nil
	}

	common.SysLog(common.LogText("Wallet tip tip_id=%s quota=%d", result.TipId, result.Quota))
	params := map[string]any{
		"quota": logger.FormatQuota(result.Quota), "pet": result.PetName, "author": result.AuthorName, "tip_id": result.TipId,
	}
	recordWalletTipLog(result.PayerId, result.TipId, common.NewMessage("打赏桌宠「{{pet}}」的作者「{{author}}」 {{quota}}（{{tip_id}}）", params))
	received := map[string]any{"quota": params["quota"], "pet": params["pet"], "tip_id": params["tip_id"]}
	recordWalletTipLog(result.PayeeId, result.TipId, common.NewMessage("你的桌宠「{{pet}}」收到打赏 {{quota}}（{{tip_id}}）", received))
	return &result, false, nil
}

// checkWalletTipTx applies every rule to a new tip. Both user rows are locked.
func checkWalletTipTx(tx *gorm.DB, order WalletTipOrder, users map[int]User, limits WalletTipLimits, now int64) error {
	payer, payerExists := users[order.PayerId]
	payee, payeeExists := users[order.PayeeId]
	if !payerExists || payer.Status != common.UserStatusEnabled {
		return ErrWalletTipPayerUnavailable
	}
	if order.PayerId == order.PayeeId {
		return ErrWalletTipSelf
	}
	payerRow, err := findMatchaPublicId(tx, order.PayerId)
	if err != nil {
		return err
	}
	payeeRow, err := findMatchaPublicId(tx, order.PayeeId)
	if err != nil {
		return err
	}
	switch {
	case payerRow == nil || payerRow.PublicId != order.Voucher.Payer:
		return ErrWalletTipVoucher
	case payerRow.TipSendFrozen:
		return ErrWalletTipFrozen
	case !payeeExists || payee.Status != common.UserStatusEnabled,
		payeeRow == nil || payeeRow.PublicId != order.Voucher.Payee || payeeRow.TipReceiveFrozen:
		return ErrWalletTipPayeeUnavailable
	}
	var spentVouchers int64
	if err := tx.Model(&MatchaWalletTip{}).Where("voucher_jti = ?", order.Voucher.Jti).Count(&spentVouchers).Error; err != nil {
		return err
	}
	if spentVouchers > 0 {
		return ErrWalletTipVoucherUsed
	}

	quota := int64(order.Quota)
	allowance, err := walletTipAllowanceTx(tx, &payer, limits, now)
	if err != nil {
		return err
	}
	dayStart := walletTransferDayStart(now)
	var toSameAuthor int64
	if err := tx.Model(&MatchaWalletTip{}).
		Where("payer_id = ? AND payee_id = ? AND created_at >= ?", order.PayerId, order.PayeeId, dayStart).
		Count(&toSameAuthor).Error; err != nil {
		return err
	}
	received, err := matchaQuotaSum(tx.Model(&MatchaWalletTip{}).Where("payee_id = ? AND created_at >= ?", order.PayeeId, dayStart), "quota")
	if err != nil {
		return err
	}
	switch {
	case quota > allowance.Balance:
		return ErrWalletTipInsufficient
	case quota > allowance.PaidLeft:
		return ErrWalletTipExceedsPaid
	case quota > limits.DailyQuota-allowance.SentToday:
		return ErrWalletTipDailyLimit
	case quota > limits.MonthlyQuota-allowance.SentLast30Days:
		return ErrWalletTipMonthlyLimit
	case toSameAuthor >= WalletTipPairDailyMax:
		return ErrWalletTipPairLimit
	case quota > limits.PayeeDailyQuota-received:
		return ErrWalletTipPayeeLimit
	}
	return nil
}

// recordWalletTipLog writes a line to one party's usage log. The tip id is the
// line's request id, which is how the summary finds both lines of a tip. The
// tip is already committed: a line that cannot be written is only reported.
func recordWalletTipLog(userId int, tipId string, content *common.Message) {
	username, _ := GetUsernameById(userId, false)
	other := NewLogOther()
	line := &Log{
		UserId: userId, Username: username, CreatedAt: common.GetTimestamp(), Type: LogTypeManage,
		Content: other.setContent([]*common.Message{content}), Other: other.JSONString(), RequestId: tipId,
	}
	if err := createLog(line); err != nil {
		common.SysLog(common.LogText("failed to record log: %s", err.Error()))
	}
}

// --- listing ---

var walletTipCursorPattern = regexp.MustCompile(`^([0-9]{1,12})\.(tip_[a-z2-7]{20})$`)

// ListWalletTips returns the account's sent or received tips, newest first,
// and the cursor of the next page ("" on the last one). Rows of received tips
// are loaded without anything about the payer.
func ListWalletTips(userId int, received bool, cursor string, limit int) (tips []MatchaWalletTip, next string, err error) {
	query := DB.Select("tip_id", "quota", "quota_per_unit", "pet_id", "pet_version", "pet_name", "status", "reversed_quota", "reversed_at", "created_at")
	if received {
		query = query.Where("payee_id = ?", userId)
	} else {
		query = DB.Where("payer_id = ?", userId)
	}
	if cursor != "" {
		match := walletTipCursorPattern.FindStringSubmatch(cursor)
		if match == nil {
			return nil, "", ErrWalletTipInvalid
		}
		at, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return nil, "", ErrWalletTipInvalid
		}
		query = query.Where("(created_at < ? OR (created_at = ? AND tip_id < ?))", at, at, match[2])
	}
	if err := query.Order("created_at DESC").Order("tip_id DESC").Limit(limit + 1).Find(&tips).Error; err != nil {
		return nil, "", err
	}
	if len(tips) > limit {
		tips = tips[:limit]
		last := tips[limit-1]
		next = strconv.FormatInt(last.CreatedAt, 10) + "." + last.TipId
	}
	return tips, next, nil
}
