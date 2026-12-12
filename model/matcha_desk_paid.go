package model

import (
	"errors"
	"math"
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	MatchaDeskPaidSourceExternal = "external"
	MatchaDeskPaidSourceBackfill = "backfill"
	MatchaDeskPaidSourceAdmin    = "admin"
	MatchaDeskPaidSourceManual   = "manual"

	matchaDeskPaymentKindTopUp        = "top_up"
	matchaDeskPaymentKindSubscription = "subscription"
)

var (
	ErrMatchaDeskPaidDisabled        = errors.New("matcha desk paid eligibility is disabled")
	ErrMatchaDeskTestAccountRequired = errors.New("matcha desk test account marker required")
	ErrMatchaDeskAdminTargetInvalid  = errors.New("matcha desk test account target is invalid")
)

// MatchaDeskPaidEligibility is the monotonic, account-level qualification used
// by the desk ticket issuer. A row means the account has qualified at least
// once; no refund path deletes it because this is an "ever paid" property.
type MatchaDeskPaidEligibility struct {
	UserId      int    `json:"user_id" gorm:"primaryKey"`
	FirstPaidAt int64  `json:"first_paid_at"`
	Source      string `json:"source" gorm:"type:varchar(16);index"`
}

func (MatchaDeskPaidEligibility) TableName() string {
	return "matcha_desk_paid_eligibilities"
}

// MatchaDeskPaidEvidence records the payment provenance used to create an
// eligibility row. TradeNo is unique so replayed callbacks and repeated
// backfills are harmless. Manual completion evidence intentionally never
// creates eligibility.
type MatchaDeskPaidEvidence struct {
	Id              int     `json:"id"`
	UserId          int     `json:"user_id" gorm:"index"`
	TradeNo         string  `json:"trade_no" gorm:"type:varchar(255);uniqueIndex"`
	PaymentKind     string  `json:"payment_kind" gorm:"type:varchar(20);index"`
	PaymentProvider string  `json:"payment_provider" gorm:"type:varchar(32);index"`
	Source          string  `json:"source" gorm:"type:varchar(16);index"`
	Amount          int64   `json:"amount"`
	Money           float64 `json:"money"`
	CreatedAt       int64   `json:"created_at" gorm:"index"`
}

func (MatchaDeskPaidEvidence) TableName() string {
	return "matcha_desk_paid_evidence"
}

// MatchaDeskTestAccount is an explicit operator-controlled marker. Paid
// eligibility can be granted manually only while this row exists.
type MatchaDeskTestAccount struct {
	UserId   int   `json:"user_id" gorm:"primaryKey"`
	MarkedAt int64 `json:"marked_at"`
	MarkedBy int   `json:"marked_by"`
}

func (MatchaDeskTestAccount) TableName() string {
	return "matcha_desk_test_accounts"
}

// MatchaDeskAdminAudit is a durable main-database record for every
// successful administrator state change. The ordinary audit log remains the
// request-facing record; this row is committed with the state mutation.
type MatchaDeskAdminAudit struct {
	Id           int    `json:"id"`
	OperatorId   int    `json:"operator_id" gorm:"index"`
	TargetUserId int    `json:"target_user_id" gorm:"index"`
	Action       string `json:"action" gorm:"type:varchar(48);index"`
	CreatedAt    int64  `json:"created_at" gorm:"index"`
}

func (MatchaDeskAdminAudit) TableName() string {
	return "matcha_desk_admin_audits"
}

const (
	matchaDeskAdminActionMarkTest  = "mark_test_account"
	matchaDeskAdminActionClearTest = "clear_test_account"
	matchaDeskAdminActionGrantPaid = "grant_paid_eligibility"
)

type matchaDeskPaidSettlement struct {
	UserId          int
	TradeNo         string
	PaymentKind     string
	PaymentProvider string
	Amount          int64
	Money           float64
	Source          string
	PaidAt          int64
}

// MatchaDeskPaidBackfillStats counts orders, except Accounts (distinct
// accounts with a qualifying order) and Marked (accounts newly qualified).
type MatchaDeskPaidBackfillStats struct {
	Scanned  int64 `json:"scanned"`
	Eligible int64 `json:"eligible"`
	Manual   int64 `json:"manual"`
	Skipped  int64 `json:"skipped"`
	Accounts int64 `json:"accounts"`
	Marked   int64 `json:"marked"`
}

var matchaDeskPaidSchemaModels = []any{
	&MatchaDeskPaidEligibility{},
	&MatchaDeskPaidEvidence{},
	&MatchaDeskTestAccount{},
	&MatchaDeskAdminAudit{},
}

// PrepareMatchaDeskPaidSchema is an explicit operator action. It is not part
// of startup migration so the feature remains inert until the operator has
// prepared the schema and enabled ticket signing.
func PrepareMatchaDeskPaidSchema() error {
	if DB == nil {
		return errors.New("database is not initialized")
	}
	return DB.AutoMigrate(matchaDeskPaidSchemaModels...)
}

func MatchaDeskPaidSchemaReady() bool {
	if DB == nil {
		return false
	}
	for _, table := range matchaDeskPaidSchemaModels {
		if !DB.Migrator().HasTable(table) {
			return false
		}
	}
	return true
}

// InitMatchaDeskPaidCLI opens only the configured primary and log databases.
// It deliberately bypasses InitResources and migrateDB, so the backfill CLI
// cannot start background services or run unrelated startup migrations.
func InitMatchaDeskPaidCLI() (func() error, error) {
	db, dbType, err := chooseDB("SQL_DSN", false)
	if err != nil {
		return nil, err
	}
	common.SetMainDatabaseType(dbType)
	logDB := db
	logType := dbType
	if os.Getenv("LOG_SQL_DSN") != "" {
		logDB, logType, err = chooseDB("LOG_SQL_DSN", true)
		if err != nil {
			_ = closeDB(db)
			return nil, err
		}
	}
	common.SetLogDatabaseType(logType)
	DB = db
	LOG_DB = logDB
	initCol()
	return func() error {
		if LOG_DB != DB {
			if err := closeDB(LOG_DB); err != nil {
				return err
			}
		}
		return closeDB(DB)
	}, nil
}

func matchaDeskExternalProvider(provider string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	switch provider {
	case PaymentProviderEpay, PaymentProviderStripe, PaymentProviderCreem,
		PaymentProviderWaffo, PaymentProviderWaffoPancake:
		return true
	default:
		return false
	}
}

func matchaDeskIsBalance(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), PaymentProviderBalance)
}

func matchaDeskPositiveMoney(money float64) bool {
	return money > 0 && !math.IsNaN(money) && !math.IsInf(money, 0)
}

// matchaDeskBoughtQuota reports a row that bought wallet quota (a subscription
// has a top-up row too, with neither value). A purchase that is no whole number
// of price units has Amount 0 and its credit in CreditQuota.
func matchaDeskBoughtQuota(topUp *TopUp) bool {
	return topUp.Amount > 0 || (topUp.CreditQuota != nil && *topUp.CreditQuota > 0)
}

func matchaDeskQualifyingTopUp(topUp *TopUp) bool {
	if topUp == nil || topUp.UserId <= 0 || topUp.TradeNo == "" ||
		topUp.Status != common.TopUpStatusSuccess ||
		matchaDeskIsBalance(topUp.PaymentMethod) ||
		!matchaDeskExternalProvider(topUp.PaymentProvider) ||
		!matchaDeskPositiveMoney(topUp.PaymentAmount()) || !matchaDeskBoughtQuota(topUp) {
		return false
	}
	return true
}

func matchaDeskQualifyingSubscription(order *SubscriptionOrder) bool {
	return order != nil && order.UserId > 0 && order.TradeNo != "" &&
		order.Status == common.TopUpStatusSuccess &&
		!matchaDeskIsBalance(order.PaymentMethod) &&
		matchaDeskExternalProvider(order.PaymentProvider) &&
		matchaDeskPositiveMoney(order.Money)
}

func matchaDeskJSONPathValue(root map[string]any, path ...string) (any, bool) {
	var current any = root
	for _, key := range path {
		values, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		found := false
		for currentKey, value := range values {
			if strings.EqualFold(currentKey, key) {
				current = value
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return current, true
}

func matchaDeskJSONPathString(root map[string]any, path ...string) string {
	value, ok := matchaDeskJSONPathValue(root, path...)
	if !ok {
		return ""
	}
	text, _ := value.(string)
	return text
}

// matchaDeskSandboxSubscription reports a stored provider payload that says
// the charge was made in a provider test mode. Payloads that do not mention
// a mode count as live, like the settlement that accepted them.
func matchaDeskSandboxSubscription(order *SubscriptionOrder) bool {
	if order == nil || strings.TrimSpace(order.ProviderPayload) == "" {
		return false
	}
	var payload map[string]any
	if err := common.UnmarshalJsonStr(order.ProviderPayload, &payload); err != nil {
		return false
	}
	switch matchaDeskNormalizeProvider(order.PaymentProvider) {
	case PaymentProviderStripe:
		live, ok := matchaDeskJSONPathValue(payload, "livemode")
		return ok && live == false
	case PaymentProviderCreem:
		return strings.EqualFold(matchaDeskJSONPathString(payload, "object", "order", "mode"), "test") ||
			strings.EqualFold(matchaDeskJSONPathString(payload, "object", "mode"), "test")
	case PaymentProviderWaffoPancake:
		mode, ok := matchaDeskJSONPathValue(payload, "mode")
		return ok && mode != "prod"
	default:
		return false
	}
}

// matchaDeskSettlementSchemaReady keeps an enabled but unprepared deployment
// from failing real payment settlements: without the tables the marker is
// skipped and the payment completes exactly as before.
func matchaDeskSettlementSchemaReady(tx *gorm.DB) bool {
	migrator := tx.Migrator()
	if migrator.HasTable(&MatchaDeskPaidEvidence{}) && migrator.HasTable(&MatchaDeskPaidEligibility{}) {
		return true
	}
	common.SysError("matcha desk paid tables are missing; run matcha-desk-paid-backfill --prepare")
	return false
}

// recordMatchaDeskPaidTx inserts provenance and the monotonic eligibility row
// in the caller's existing settlement transaction. It returns whether this
// call newly qualified the account.
func recordMatchaDeskPaidTx(tx *gorm.DB, payment matchaDeskPaidSettlement) (bool, error) {
	if tx == nil || payment.UserId <= 0 || payment.TradeNo == "" {
		return false, errors.New("invalid matcha desk payment evidence")
	}
	var manualCount int64
	if err := tx.Model(&MatchaDeskPaidEvidence{}).
		Where("trade_no = ? AND source = ?", payment.TradeNo, MatchaDeskPaidSourceManual).
		Count(&manualCount).Error; err != nil {
		return false, err
	}
	if manualCount > 0 {
		return false, nil
	}

	now := common.GetTimestamp()
	if payment.Source == "" {
		payment.Source = MatchaDeskPaidSourceExternal
	}
	evidence := &MatchaDeskPaidEvidence{
		UserId:          payment.UserId,
		TradeNo:         payment.TradeNo,
		PaymentKind:     payment.PaymentKind,
		PaymentProvider: payment.PaymentProvider,
		Source:          payment.Source,
		Amount:          payment.Amount,
		Money:           payment.Money,
		CreatedAt:       now,
	}
	evidenceResult := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(evidence)
	if evidenceResult.Error != nil {
		return false, evidenceResult.Error
	}
	firstPaidAt := now
	if payment.PaidAt > 0 && payment.PaidAt < now {
		firstPaidAt = payment.PaidAt
	}
	eligibility := &MatchaDeskPaidEligibility{
		UserId:      payment.UserId,
		FirstPaidAt: firstPaidAt,
		Source:      payment.Source,
	}
	eligibilityResult := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(eligibility)
	if eligibilityResult.Error != nil {
		return false, eligibilityResult.Error
	}
	return eligibilityResult.RowsAffected > 0, nil
}

func matchaDeskVerifiedPaidMoney(values []float64) float64 {
	if len(values) == 0 || !matchaDeskPositiveMoney(values[0]) {
		return 0
	}
	return values[0]
}

func recordMatchaDeskExternalTopUpTx(tx *gorm.DB, topUp *TopUp, verifiedPaidMoney ...float64) error {
	if !common.MatchaDeskTicketsEnabled() || !matchaDeskQualifyingTopUp(topUp) {
		return nil
	}
	paidMoney := matchaDeskVerifiedPaidMoney(verifiedPaidMoney)
	if paidMoney <= 0 || !matchaDeskSettlementSchemaReady(tx) {
		return nil
	}
	_, err := recordMatchaDeskPaidTx(tx, matchaDeskPaidSettlement{
		UserId:          topUp.UserId,
		TradeNo:         topUp.TradeNo,
		PaymentKind:     matchaDeskPaymentKindTopUp,
		PaymentProvider: topUp.PaymentProvider,
		Amount:          topUp.Amount,
		Money:           paidMoney,
		Source:          MatchaDeskPaidSourceExternal,
	})
	return err
}

func recordMatchaDeskExternalTopUpAfterSettlement(tx *gorm.DB, topUp *TopUp, settleErr error, verifiedPaidMoney ...float64) error {
	if settleErr != nil {
		return settleErr
	}
	return recordMatchaDeskExternalTopUpTx(tx, topUp, verifiedPaidMoney...)
}

func recordMatchaDeskExternalSubscriptionTx(tx *gorm.DB, order *SubscriptionOrder, verifiedPaidMoney ...float64) error {
	if !common.MatchaDeskTicketsEnabled() || !matchaDeskQualifyingSubscription(order) {
		return nil
	}
	paidMoney := matchaDeskVerifiedPaidMoney(verifiedPaidMoney)
	if paidMoney <= 0 || !matchaDeskSettlementSchemaReady(tx) {
		return nil
	}
	_, err := recordMatchaDeskPaidTx(tx, matchaDeskPaidSettlement{
		UserId:          order.UserId,
		TradeNo:         order.TradeNo,
		PaymentKind:     matchaDeskPaymentKindSubscription,
		PaymentProvider: order.PaymentProvider,
		Amount:          0,
		Money:           paidMoney,
		Source:          MatchaDeskPaidSourceExternal,
	})
	return err
}

func recordMatchaDeskManualTopUpTx(tx *gorm.DB, topUp *TopUp) error {
	if !common.MatchaDeskTicketsEnabled() || topUp == nil || topUp.UserId <= 0 || topUp.TradeNo == "" ||
		!matchaDeskSettlementSchemaReady(tx) {
		return nil
	}
	evidence := &MatchaDeskPaidEvidence{
		UserId:          topUp.UserId,
		TradeNo:         topUp.TradeNo,
		PaymentKind:     matchaDeskPaymentKindTopUp,
		PaymentProvider: topUp.PaymentProvider,
		Source:          MatchaDeskPaidSourceManual,
		Amount:          topUp.Amount,
		Money:           topUp.PaymentAmount(),
		CreatedAt:       common.GetTimestamp(),
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(evidence).Error
}

func recordMatchaDeskAdminAuditTx(tx *gorm.DB, operatorID, targetUserID int, action string) error {
	if tx == nil || operatorID <= 0 || targetUserID <= 0 || action == "" {
		return errors.New("invalid matcha desk admin audit")
	}
	return tx.Create(&MatchaDeskAdminAudit{
		OperatorId:   operatorID,
		TargetUserId: targetUserID,
		Action:       action,
		CreatedAt:    common.GetTimestamp(),
	}).Error
}

// MatchaDeskRemoteEligible decides the paid claim of a desk-remote ticket.
// Administrators and root qualify without a payment record: they can add
// balance to their own account, so asking them to pay proves nothing. Nothing
// is written to matcha_desk_paid_eligibilities for them, and the marker is not
// even read. Everyone else needs the persisted lifetime marker. role must come
// from the authenticated session (the user row, not the request body).
func MatchaDeskRemoteEligible(userID, role int) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	if role >= common.RoleAdminUser {
		return true, nil
	}
	return MatchaDeskEverPaid(userID)
}

// MatchaDeskEverPaid reports the persisted lifetime qualification. It is
// intentionally independent of the feature switch so a prepared database can
// be checked before signing is enabled.
func MatchaDeskEverPaid(userID int) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	var count int64
	if err := DB.Model(&MatchaDeskPaidEligibility{}).Where("user_id = ?", userID).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func validateMatchaDeskAdminTarget(user *User, operatorID int) error {
	if user == nil || user.Id <= 0 || user.Id == operatorID ||
		user.Status != common.UserStatusEnabled || user.Role != common.RoleCommonUser {
		return ErrMatchaDeskAdminTargetInvalid
	}
	return nil
}

func SetMatchaDeskTestAccount(userID, operatorID int) error {
	if !common.MatchaDeskTicketsEnabled() {
		return ErrMatchaDeskPaidDisabled
	}
	if userID <= 0 || operatorID <= 0 {
		return ErrMatchaDeskTestAccountRequired
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id", "status", "role").First(&user, userID).Error; err != nil {
			return err
		}
		if err := validateMatchaDeskAdminTarget(&user, operatorID); err != nil {
			return err
		}
		row := &MatchaDeskTestAccount{UserId: userID, MarkedAt: common.GetTimestamp(), MarkedBy: operatorID}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "user_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"marked_at", "marked_by"}),
		}).Create(row).Error; err != nil {
			return err
		}
		return recordMatchaDeskAdminAuditTx(tx, operatorID, userID, matchaDeskAdminActionMarkTest)
	})
}

func ClearMatchaDeskTestAccount(userID, operatorID int) error {
	if !common.MatchaDeskTicketsEnabled() {
		return ErrMatchaDeskPaidDisabled
	}
	if userID <= 0 || operatorID <= 0 {
		return ErrMatchaDeskTestAccountRequired
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id", "status", "role").First(&user, userID).Error; err != nil {
			return err
		}
		if err := validateMatchaDeskAdminTarget(&user, operatorID); err != nil {
			return err
		}
		var eligibility MatchaDeskPaidEligibility
		if err := tx.Where("user_id = ?", userID).First(&eligibility).Error; err == nil {
			if eligibility.Source == MatchaDeskPaidSourceAdmin {
				return ErrMatchaDeskTestAccountRequired
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err := tx.Where("user_id = ?", userID).Delete(&MatchaDeskTestAccount{}).Error; err != nil {
			return err
		}
		return recordMatchaDeskAdminAuditTx(tx, operatorID, userID, matchaDeskAdminActionClearTest)
	})
}

func SetMatchaDeskPaidForTestAccount(userID, operatorID int) error {
	if !common.MatchaDeskTicketsEnabled() {
		return ErrMatchaDeskPaidDisabled
	}
	if userID <= 0 || operatorID <= 0 {
		return ErrMatchaDeskTestAccountRequired
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id", "status", "role").First(&user, userID).Error; err != nil {
			return err
		}
		if err := validateMatchaDeskAdminTarget(&user, operatorID); err != nil {
			return err
		}
		var marker MatchaDeskTestAccount
		if err := tx.Where("user_id = ?", userID).First(&marker).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrMatchaDeskTestAccountRequired
			}
			return err
		}
		_, err := recordMatchaDeskPaidTx(tx, matchaDeskPaidSettlement{
			UserId:      userID,
			TradeNo:     "admin-" + common.GetRandomString(32),
			PaymentKind: "admin",
			Source:      MatchaDeskPaidSourceAdmin,
		})
		if err != nil {
			return err
		}
		return recordMatchaDeskAdminAuditTx(tx, operatorID, userID, matchaDeskAdminActionGrantPaid)
	})
}

func matchaDeskNormalizeProvider(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case PaymentProviderEpay, "alipay", "wxpay", "wechat":
		return PaymentProviderEpay
	case PaymentProviderStripe:
		return PaymentProviderStripe
	case PaymentProviderCreem:
		return PaymentProviderCreem
	case PaymentProviderWaffo:
		return PaymentProviderWaffo
	case PaymentProviderWaffoPancake:
		return PaymentProviderWaffoPancake
	case PaymentProviderBalance, "admin":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return ""
	}
}

// matchaDeskTopUpProvider names the external provider of a stored top-up.
// Rows written before the provider column existed only carry the method.
// Top-up rows are only created by the external payment flows, so on such a
// row any method other than balance came from one of them (Epay for every
// method it does not name itself).
func matchaDeskTopUpProvider(topUp *TopUp) string {
	if provider := strings.TrimSpace(topUp.PaymentProvider); provider != "" {
		normalized := matchaDeskNormalizeProvider(provider)
		if matchaDeskExternalProvider(normalized) {
			return normalized
		}
		return ""
	}
	method := strings.ToLower(strings.TrimSpace(topUp.PaymentMethod))
	if method == "" || method == PaymentProviderBalance || method == "admin" {
		return ""
	}
	if normalized := matchaDeskNormalizeProvider(method); matchaDeskExternalProvider(normalized) {
		return normalized
	}
	return PaymentProviderEpay
}

func matchaDeskBackfillTopUp(topUp *TopUp) bool {
	return topUp != nil && topUp.UserId > 0 && topUp.TradeNo != "" &&
		topUp.Status == common.TopUpStatusSuccess && matchaDeskBoughtQuota(topUp) &&
		matchaDeskPositiveMoney(topUp.PaymentAmount()) && !matchaDeskIsBalance(topUp.PaymentMethod) &&
		matchaDeskTopUpProvider(topUp) != ""
}

const (
	matchaDeskManualLogLead   = 60
	matchaDeskManualLogWindow = 600
)

// matchaDeskAdminCompletionLog recognizes the top-up log ManualCompleteTopUp
// writes, in the current and the older Chinese wording.
func matchaDeskAdminCompletionLog(log *Log) bool {
	if strings.Contains(log.Content, "管理员补单") ||
		strings.Contains(strings.ToLower(log.Content), "administrator completed") {
		return true
	}
	var other map[string]any
	if log.Other == "" || common.UnmarshalJsonStr(log.Other, &other) != nil {
		return false
	}
	if method, ok := matchaDeskJSONPathValue(other, "admin_info", "callback_payment_method"); ok && method == "admin" {
		return true
	}
	method, ok := matchaDeskJSONPathValue(other, "callback_payment_method")
	return ok && method == "admin"
}

// matchaDeskManualCompletion reports a top-up an administrator completed by
// hand: recorded as such since this patch or, for older rows, followed by
// the administrator-completion log for the same account. Another top-up of
// that account completing in the same window is excluded as well.
func matchaDeskManualCompletion(topUp *TopUp) (bool, error) {
	var manual int64
	if err := DB.Model(&MatchaDeskPaidEvidence{}).
		Where("trade_no = ? AND source = ?", topUp.TradeNo, MatchaDeskPaidSourceManual).
		Count(&manual).Error; err != nil {
		return false, err
	}
	if manual > 0 {
		return true, nil
	}
	query := LOG_DB.Model(&Log{}).Select("content", "other").
		Where("user_id = ? AND type = ?", topUp.UserId, LogTypeTopup)
	if topUp.CompleteTime > 0 {
		query = query.Where("created_at BETWEEN ? AND ?",
			topUp.CompleteTime-matchaDeskManualLogLead, topUp.CompleteTime+matchaDeskManualLogWindow)
	} else if topUp.CreateTime > 0 {
		query = query.Where("created_at >= ?", topUp.CreateTime)
	}
	var logs []Log
	if err := query.Find(&logs).Error; err != nil {
		return false, err
	}
	for i := range logs {
		if matchaDeskAdminCompletionLog(&logs[i]) {
			return true, nil
		}
	}
	return false, nil
}

// BackfillMatchaDeskPaid qualifies accounts from historical successful
// payments. It is a separate operator command, a dry run unless apply is
// set, safe to repeat, and never part of startup.
//
// Top-ups: every successful row with a positive amount and price that was
// not paid from the balance, except the ones an administrator completed by
// hand. Subscriptions: every successful external order with a positive
// price whose stored callback does not say it was a test-mode charge.
// Recorded money is the order's own price; live settlements record the
// provider-verified amount instead.
func BackfillMatchaDeskPaid(apply bool) (stats MatchaDeskPaidBackfillStats, err error) {
	accounts := make(map[int]struct{})
	record := func(payment matchaDeskPaidSettlement) error {
		stats.Eligible++
		if _, seen := accounts[payment.UserId]; !seen {
			accounts[payment.UserId] = struct{}{}
			stats.Accounts++
		}
		if !apply {
			return nil
		}
		return DB.Transaction(func(tx *gorm.DB) error {
			marked, txErr := recordMatchaDeskPaidTx(tx, payment)
			if txErr == nil && marked {
				stats.Marked++
			}
			return txErr
		})
	}

	var topUps []TopUp
	err = DB.Where("status = ?", common.TopUpStatusSuccess).Order("id").
		FindInBatches(&topUps, 500, func(_ *gorm.DB, _ int) error {
			for i := range topUps {
				order := &topUps[i]
				stats.Scanned++
				if !matchaDeskBackfillTopUp(order) {
					stats.Skipped++
					continue
				}
				manual, manualErr := matchaDeskManualCompletion(order)
				if manualErr != nil {
					return manualErr
				}
				if manual {
					stats.Manual++
					continue
				}
				if recordErr := record(matchaDeskPaidSettlement{
					UserId:          order.UserId,
					TradeNo:         order.TradeNo,
					PaymentKind:     matchaDeskPaymentKindTopUp,
					PaymentProvider: matchaDeskTopUpProvider(order),
					Amount:          order.Amount,
					Money:           order.PaymentAmount(),
					Source:          MatchaDeskPaidSourceBackfill,
					PaidAt:          order.CompleteTime,
				}); recordErr != nil {
					return recordErr
				}
			}
			return nil
		}).Error
	if err != nil {
		return stats, err
	}

	var orders []SubscriptionOrder
	err = DB.Where("status = ?", common.TopUpStatusSuccess).Order("id").
		FindInBatches(&orders, 500, func(_ *gorm.DB, _ int) error {
			for i := range orders {
				order := &orders[i]
				stats.Scanned++
				if !matchaDeskQualifyingSubscription(order) || matchaDeskSandboxSubscription(order) {
					stats.Skipped++
					continue
				}
				if recordErr := record(matchaDeskPaidSettlement{
					UserId:          order.UserId,
					TradeNo:         order.TradeNo,
					PaymentKind:     matchaDeskPaymentKindSubscription,
					PaymentProvider: matchaDeskNormalizeProvider(order.PaymentProvider),
					Money:           order.Money,
					Source:          MatchaDeskPaidSourceBackfill,
					PaidAt:          order.CompleteTime,
				}); recordErr != nil {
					return recordErr
				}
			}
			return nil
		}).Error
	return stats, err
}
