package model

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"

	"gorm.io/gorm"
)

// Fork (抹茶公益站): administrator side of tipping: reversal, freezing and the
// hourly reconciliation (docs/matcha/wallet-tip.md).

// outranksWalletTipUser is the rule AdjustUserQuota applies: root may act on
// everyone, other administrators only on lower roles.
func outranksWalletTipUser(operatorRole int, user User) bool {
	return operatorRole == common.RoleRootUser || operatorRole > user.Role
}

// ReverseWalletTip takes min(payee balance, tip) back from the payee and gives
// exactly that to the payer. A tip is reversed at most once. It works while
// tipping is switched off and when the payee is disabled or deleted.
func ReverseWalletTip(tipId string, operatorId, operatorRole int, reason string) (*MatchaWalletTip, error) {
	if !WalletTipModeSupported() {
		return nil, ErrWalletTipUnavailable
	}
	var found []MatchaWalletTip
	if err := DB.Where("tip_id = ?", tipId).Limit(1).Find(&found).Error; err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrWalletTipNotFound
	}
	lockOrder, err := walletTipLockOrder(found[0].PayerId, found[0].PayeeId)
	if err != nil {
		return nil, err
	}
	var tip MatchaWalletTip
	err = walletTipTransaction(func(tx *gorm.DB) error {
		tip = MatchaWalletTip{}
		// A deleted payee's balance can still be taken back.
		withDeleted := tx.Unscoped().Session(&gorm.Session{})
		users, err := lockWalletTipUsers(withDeleted, lockOrder)
		if err != nil {
			return err
		}
		if err := lockForUpdate(tx).Where("id = ?", found[0].Id).First(&tip).Error; err != nil {
			return err
		}
		if tip.Status != WalletTipStatusSuccess {
			return ErrWalletTipAlreadyReversed
		}
		payer, payerExists := users[tip.PayerId]
		payee, payeeExists := users[tip.PayeeId]
		if !payerExists || payer.DeletedAt.Valid {
			return ErrWalletTipPayerUnavailable
		}
		if !outranksWalletTipUser(operatorRole, payer) || payeeExists && !outranksWalletTipUser(operatorRole, payee) {
			return ErrWalletTipOperatorForbidden
		}
		amount := min(payee.Quota, tip.Quota)
		if amount <= 0 {
			return ErrWalletTipNothingToReverse
		}
		if err := moveWalletTipQuota(withDeleted, tip.PayeeId, tip.PayerId, amount, ErrWalletTipNothingToReverse, ErrWalletTipPayerUnavailable); err != nil {
			return err
		}
		tip.Status, tip.ReversedQuota, tip.ReversedAt, tip.ReversedBy, tip.ReverseReason =
			WalletTipStatusReversed, amount, common.GetTimestamp(), operatorId, reason
		if err := tx.Model(&tip).Select("status", "reversed_quota", "reversed_at", "reversed_by", "reverse_reason").Updates(tip).Error; err != nil {
			return err
		}
		return walletTipStep("reversed")
	})
	if err != nil {
		return nil, err
	}
	common.SysLog(common.LogText("Wallet tip reversed tip_id=%s quota=%d of %d", tip.TipId, tip.ReversedQuota, tip.Quota))
	params := map[string]any{"quota": logger.FormatQuota(tip.ReversedQuota), "pet": tip.PetName, "tip_id": tip.TipId}
	RecordLog(tip.PayerId, LogTypeManage, common.NewMessage("打赏桌宠「{{pet}}」的一笔已被管理员撤销，退回 {{quota}}（{{tip_id}}）", params))
	RecordLog(tip.PayeeId, LogTypeManage, common.NewMessage("你的桌宠「{{pet}}」收到的一笔打赏已被管理员撤销，扣回 {{quota}}（{{tip_id}}）", params))
	return &tip, nil
}

// SetWalletTipFreeze stops or allows an account's sending and receiving of
// tips; nil leaves a side as it is. It waits for a tip in progress, and every
// later tip sees the new flags.
func SetWalletTipFreeze(userId, operatorRole int, send, receive *bool) (*MatchaPublicId, error) {
	var exists int64
	if err := DB.Model(&User{}).Where("id = ?", userId).Count(&exists).Error; err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	if _, err := EnsureMatchaPublicId(userId); err != nil {
		return nil, err
	}
	var row *MatchaPublicId
	err := DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id", "role").Where("id = ?", userId).First(&user).Error; err != nil {
			return err
		}
		if !outranksWalletTipUser(operatorRole, user) {
			return ErrWalletTipOperatorForbidden
		}
		updates := map[string]any{}
		if send != nil {
			updates["tip_send_frozen"] = *send
		}
		if receive != nil {
			updates["tip_receive_frozen"] = *receive
		}
		if len(updates) > 0 {
			if err := tx.Model(&MatchaPublicId{}).Where("user_id = ?", userId).Updates(updates).Error; err != nil {
				return err
			}
		}
		var err error
		if row, err = findMatchaPublicId(tx, userId); err == nil && row == nil {
			err = errors.New("public id missing")
		}
		return err
	})
	return row, err
}

// WalletTipPayeeSummary is one author in the summary's list of who receives
// from the most accounts.
type WalletTipPayeeSummary struct {
	UserId   int    `json:"user_id"`
	PublicId string `json:"public_id"`
	Payers   int64  `json:"payers"`
	Tips     int64  `json:"tips"`
	Quota    int64  `json:"quota"`
}

// WalletTipSummary holds totals and the three reconciliation figures, each of
// which must be 0.
type WalletTipSummary struct {
	Tips          int64 `json:"tips"`
	Quota         int64 `json:"quota"`
	Reversed      int64 `json:"reversed"`
	ReversedQuota int64 `json:"reversed_quota"`
	TipsToday     int64 `json:"tips_today"`
	QuotaToday    int64 `json:"quota_today"`

	// LogDifference is 2 × tips − usage log lines about them, for tips made
	// since yesterday 00:00 (UTC+8) and at least a minute ago.
	LogDifference int64 `json:"log_difference"`
	SelfTips      int64 `json:"self_tips"`
	// OverLimit counts accounts over a daily or 30-day limit now in force, and
	// payer-author pairs over the daily number.
	OverLimit int64 `json:"over_limit"`
	OK        bool  `json:"ok"`

	TopPayees []WalletTipPayeeSummary `json:"top_payees_30_days"`
}

// SummarizeWalletTips reads everything the hourly check needs.
func SummarizeWalletTips(limits WalletTipLimits) (*WalletTipSummary, error) {
	now := common.GetTimestamp()
	dayStart := walletTransferDayStart(now)
	var s WalletTipSummary
	tips := func() *gorm.DB { return DB.Model(&MatchaWalletTip{}) }
	for _, figure := range []struct {
		query *gorm.DB
		count *int64
		sum   *int64
		of    string
	}{
		{tips(), &s.Tips, &s.Quota, "quota"},
		{tips().Where("status = ?", WalletTipStatusReversed), &s.Reversed, &s.ReversedQuota, "reversed_quota"},
		{tips().Where("created_at >= ?", dayStart), &s.TipsToday, &s.QuotaToday, "quota"},
	} {
		query := figure.query.Session(&gorm.Session{})
		if err := query.Count(figure.count).Error; err != nil {
			return nil, err
		}
		var err error
		if *figure.sum, err = matchaQuotaSum(query, figure.of); err != nil {
			return nil, err
		}
	}
	if err := tips().Where("payer_id = payee_id").Count(&s.SelfTips).Error; err != nil {
		return nil, err
	}

	var recent []string
	if err := tips().Where("created_at >= ? AND created_at <= ?", dayStart-24*60*60, now-60).Pluck("tip_id", &recent).Error; err != nil {
		return nil, err
	}
	s.LogDifference = 2 * int64(len(recent))
	for len(recent) > 0 {
		chunk := recent[:min(len(recent), 200)]
		recent = recent[len(chunk):]
		var lines int64
		if err := LOG_DB.Model(&Log{}).Where("type = ? AND request_id IN ?", LogTypeManage, chunk).Count(&lines).Error; err != nil {
			return nil, err
		}
		s.LogDifference -= lines
	}

	monthStart := now - walletTipMonthSeconds
	for _, rule := range []struct {
		since  int64
		by     string
		having string
		limit  int64
	}{
		{dayStart, "payer_id", "SUM(quota) > ?", limits.DailyQuota},
		{monthStart, "payer_id", "SUM(quota) > ?", limits.MonthlyQuota},
		{dayStart, "payee_id", "SUM(quota) > ?", limits.PayeeDailyQuota},
		{dayStart, "payer_id, payee_id", "COUNT(*) > ?", WalletTipPairDailyMax},
	} {
		var over int64
		groups := tips().Select("COUNT(*) AS n").Where("created_at >= ?", rule.since).Group(rule.by).Having(rule.having, rule.limit)
		if err := DB.Table("(?) AS over_limit", groups).Count(&over).Error; err != nil {
			return nil, err
		}
		s.OverLimit += over
	}
	s.OK = s.LogDifference == 0 && s.SelfTips == 0 && s.OverLimit == 0

	if err := tips().Select("payee_id AS user_id, COUNT(DISTINCT payer_id) AS payers, COUNT(*) AS tips, SUM(quota) AS quota").
		Where("created_at >= ?", monthStart).Group("payee_id").
		Order("payers DESC").Order("user_id").Limit(10).Scan(&s.TopPayees).Error; err != nil {
		return nil, err
	}
	for i := range s.TopPayees {
		row, err := findMatchaPublicId(DB, s.TopPayees[i].UserId)
		if err != nil {
			return nil, err
		}
		if row != nil {
			s.TopPayees[i].PublicId = row.PublicId
		}
	}
	return &s, nil
}
