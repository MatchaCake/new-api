package model

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Fork tests for wallet transfer-out (matcha_wallet_transfer.go). One USD is
// 500000 quota, as on the site; the list price is ¥7 per $1.

const wtUSD = 500000

var wtLimits = WalletTransferLimits{DailyLimitQuota: 50 * wtUSD}

func setupWalletTransferTest(t *testing.T) ed25519.PublicKey {
	t.Helper()
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&MatchaWalletTransfer{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM matcha_wallet_transfers") })
	setWalletTransferTestUnits(t)
	resetBatchUpdateTestState(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	setWalletTransferSigningKey(priv)
	t.Cleanup(func() { setWalletTransferSigningKey(nil) })
	return pub
}

// setWalletTransferTestUnits sets $1 = 500000 quota and the Epay list price
// to ¥7 per $1 for the test.
func setWalletTransferTestUnits(t *testing.T) {
	t.Helper()
	oldUnit, oldPrice := common.QuotaPerUnit, operation_setting.Price
	common.QuotaPerUnit = wtUSD
	operation_setting.Price = 7
	t.Cleanup(func() { common.QuotaPerUnit, operation_setting.Price = oldUnit, oldPrice })
}

// wtKey makes a valid idempotency key.
func wtKey(s string) string {
	return fmt.Sprintf("test-key-%016s", s)
}

func wtPaidTopUp(t *testing.T, userId int, provider string, amount int64, money float64, status string) {
	t.Helper()
	require.NoError(t, DB.Create(&TopUp{
		UserId: userId, Amount: amount, Money: money, TradeNo: "T" + common.GetRandomString(12),
		PaymentMethod: "alipay", PaymentProvider: provider, CreateTime: common.GetTimestamp(), Status: status,
	}).Error)
}

func wtUser(t *testing.T, balance int, paidUSD int64) User {
	t.Helper()
	u := createReserveTestUser(t, balance)
	if paidUSD > 0 {
		wtPaidTopUp(t, u.Id, PaymentProviderEpay, paidUSD, float64(paidUSD)*7, common.TopUpStatusSuccess)
	}
	return u
}

func wtRows(t *testing.T, userId int) []MatchaWalletTransfer {
	t.Helper()
	var rows []MatchaWalletTransfer
	require.NoError(t, DB.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	return rows
}

func TestWalletTransferDebitsRecordsLogsAndSigns(t *testing.T) {
	pub := setupWalletTransferTest(t)
	u := wtUser(t, 10*wtUSD, 10)

	tr, replayed, err := CreateWalletTransferOut(u.Id, 3*wtUSD, "matcha-camera", wtKey("a"), wtLimits)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, 7*wtUSD, getUserQuotaFromDB(t, u.Id))
	assert.True(t, strings.HasPrefix(tr.TransferId, "wt_"))
	assert.Equal(t, wtUSD, tr.QuotaPerUnit)
	assert.Equal(t, 10*wtUSD, tr.BalanceBefore)
	rows := wtRows(t, u.Id)
	require.Len(t, rows, 1)
	assert.Equal(t, tr.TransferId, rows[0].TransferId)

	var logs int64
	require.NoError(t, LOG_DB.Model(&Log{}).Where("user_id = ? AND type = ? AND content LIKE ?", u.Id, LogTypeManage, "%Matcha Camera%").Count(&logs).Error)
	assert.Equal(t, int64(1), logs, "the wallet history shows the transfer")

	receipt, sig, err := SignWalletTransfer(tr)
	require.NoError(t, err)
	assert.True(t, VerifyWalletTransferReceipt(pub, receipt, sig))
	var r WalletTransferReceipt
	require.NoError(t, json.Unmarshal([]byte(receipt), &r))
	assert.Equal(t, WalletTransferReceipt{Version: 1, KeyId: WalletTransferKeyId(pub), TransferId: tr.TransferId, UserId: u.Id,
		Destination: "matcha-camera", IdempotencyKey: wtKey("a"), Quota: 3 * wtUSD, QuotaPerUnit: wtUSD, CreatedAt: tr.CreatedAt}, r)
	// Any change to the receipt or another key breaks the signature.
	assert.False(t, VerifyWalletTransferReceipt(pub, strings.Replace(receipt, `"quota":1500000`, `"quota":2500000`, 1), sig))
	otherPub, _, _ := ed25519.GenerateKey(nil)
	assert.False(t, VerifyWalletTransferReceipt(otherPub, receipt, sig))
	// Deterministic: signing again gives the same bytes (replays and queries).
	receipt2, sig2, err := SignWalletTransfer(tr)
	require.NoError(t, err)
	assert.Equal(t, receipt, receipt2)
	assert.Equal(t, sig, sig2)
}

func TestWalletTransferReplayDoesNotDebitTwice(t *testing.T) {
	setupWalletTransferTest(t)
	u := wtUser(t, 10*wtUSD, 10)
	first, _, err := CreateWalletTransferOut(u.Id, 2*wtUSD, "matcha-camera", wtKey("r"), wtLimits)
	require.NoError(t, err)
	for range 3 {
		again, replayed, err := CreateWalletTransferOut(u.Id, 2*wtUSD, "matcha-camera", wtKey("r"), wtLimits)
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, first.TransferId, again.TransferId)
	}
	assert.Equal(t, 8*wtUSD, getUserQuotaFromDB(t, u.Id))
	assert.Len(t, wtRows(t, u.Id), 1)

	// Same key, different amount or destination: refused, nothing debited.
	_, _, err = CreateWalletTransferOut(u.Id, 3*wtUSD, "matcha-camera", wtKey("r"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferIdempotencyKeyUsed)
	_, _, err = CreateWalletTransferOut(u.Id, 2*wtUSD, "elsewhere", wtKey("r"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferIdempotencyKeyUsed)
	assert.Equal(t, 8*wtUSD, getUserQuotaFromDB(t, u.Id))

	// Keys are per user: another user may use the same key.
	v := wtUser(t, 5*wtUSD, 5)
	other, replayed, err := CreateWalletTransferOut(v.Id, wtUSD, "matcha-camera", wtKey("r"), wtLimits)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.NotEqual(t, first.TransferId, other.TransferId)
}

func TestWalletTransferRollsBackWhenTheTransactionFails(t *testing.T) {
	setupWalletTransferTest(t)
	u := wtUser(t, 10*wtUSD, 10)
	walletTransferTestHookAfterDebit = func(tx *gorm.DB) error { return errors.New("boom after debit") }
	_, _, err := CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("x"), wtLimits)
	walletTransferTestHookAfterDebit = nil
	require.Error(t, err)
	assert.Equal(t, 10*wtUSD, getUserQuotaFromDB(t, u.Id), "debit rolled back")
	assert.Empty(t, wtRows(t, u.Id), "no transfer row")

	// The same key works afterwards (the failed attempt left nothing behind).
	_, replayed, err := CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("x"), wtLimits)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, 6*wtUSD, getUserQuotaFromDB(t, u.Id))
}

func TestWalletTransferBalanceBoundary(t *testing.T) {
	setupWalletTransferTest(t)
	u := wtUser(t, 3*wtUSD-1, 10)
	_, _, err := CreateWalletTransferOut(u.Id, 3*wtUSD, "matcha-camera", wtKey("b1"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferInsufficient)
	assert.Equal(t, 3*wtUSD-1, getUserQuotaFromDB(t, u.Id))
	_, _, err = CreateWalletTransferOut(u.Id, 3*wtUSD-1, "matcha-camera", wtKey("b2"), wtLimits)
	require.NoError(t, err)
	assert.Equal(t, 0, getUserQuotaFromDB(t, u.Id))
	_, _, err = CreateWalletTransferOut(u.Id, 1, "matcha-camera", wtKey("b3"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferInsufficient)
	assert.Equal(t, 0, getUserQuotaFromDB(t, u.Id))
	assert.Len(t, wtRows(t, u.Id), 1)
}

func TestWalletTransferPaidLimitBoundary(t *testing.T) {
	setupWalletTransferTest(t)
	// $20 balance but only $2 bought with money.
	u := wtUser(t, 20*wtUSD, 2)
	_, _, err := CreateWalletTransferOut(u.Id, 2*wtUSD+1, "matcha-camera", wtKey("p1"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid)
	_, _, err = CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey("p2"), wtLimits)
	require.NoError(t, err)
	_, _, err = CreateWalletTransferOut(u.Id, wtUSD+1, "matcha-camera", wtKey("p3"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid, "already transferred counts against the paid total")
	_, _, err = CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey("p4"), wtLimits)
	require.NoError(t, err)
	_, _, err = CreateWalletTransferOut(u.Id, 1, "matcha-camera", wtKey("p5"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid)
	assert.Equal(t, 18*wtUSD, getUserQuotaFromDB(t, u.Id))

	a, err := GetWalletTransferAllowance(u.Id, wtLimits)
	require.NoError(t, err)
	assert.Equal(t, int64(0), a.Available)
	assert.Equal(t, int64(2*wtUSD), a.PaidQuota)
	assert.Equal(t, int64(2*wtUSD), a.Transferred)
}

func TestWalletTransferDailyLimitBoundary(t *testing.T) {
	setupWalletTransferTest(t)
	u := wtUser(t, 100*wtUSD, 100)
	limits := WalletTransferLimits{DailyLimitQuota: 5 * wtUSD}
	// A transfer from yesterday (UTC+8) does not count today.
	require.NoError(t, DB.Create(&MatchaWalletTransfer{TransferId: "wt_yesterday", UserId: u.Id, IdempotencyKey: wtKey("old"),
		Destination: "matcha-camera", Quota: 5 * wtUSD, QuotaPerUnit: wtUSD, Status: WalletTransferStatusSuccess,
		CreatedAt: walletTransferDayStart(common.GetTimestamp()) - 1}).Error)

	_, _, err := CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("d1"), limits)
	require.NoError(t, err)
	_, _, err = CreateWalletTransferOut(u.Id, wtUSD+1, "matcha-camera", wtKey("d2"), limits)
	assert.ErrorIs(t, err, ErrWalletTransferDailyLimit)
	_, _, err = CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey("d3"), limits)
	require.NoError(t, err)
	_, _, err = CreateWalletTransferOut(u.Id, 1, "matcha-camera", wtKey("d4"), limits)
	assert.ErrorIs(t, err, ErrWalletTransferDailyLimit)
	assert.Equal(t, 95*wtUSD, getUserQuotaFromDB(t, u.Id))
}

// Only quota that a paid top-up credited counts; free quota of any kind and
// unpaid orders do not.
func TestWalletTransferPaidTotalCountsOnlyPaidTopUps(t *testing.T) {
	setupWalletTransferTest(t)
	u := createReserveTestUser(t, 1000*wtUSD)
	paid := func() int64 {
		a, err := GetWalletTransferAllowance(u.Id, wtLimits)
		require.NoError(t, err)
		return a.PaidQuota
	}
	assert.Equal(t, int64(0), paid(), "balance from redemption codes, check-in, rewards or admin is never in top_ups")

	wtPaidTopUp(t, u.Id, PaymentProviderEpay, 3, 21, common.TopUpStatusPending)
	wtPaidTopUp(t, u.Id, PaymentProviderEpay, 4, 28, common.TopUpStatusFailed)
	wtPaidTopUp(t, u.Id, PaymentProviderEpay, 5, 35, common.TopUpStatusExpired)
	assert.Equal(t, int64(0), paid(), "unpaid orders do not count")

	// Trial pack: the TopUp row holds the paid $1 only; the bonus $1 is
	// credited without a row of its own.
	wtPaidTopUp(t, u.Id, PaymentProviderEpay, 1, 7, common.TopUpStatusSuccess)
	assert.Equal(t, int64(wtUSD), paid())
	// Subscriptions write a success row with Amount 0 and no provider.
	wtPaidTopUp(t, u.Id, "", 0, 9.9, common.TopUpStatusSuccess)
	wtPaidTopUp(t, u.Id, PaymentProviderBalance, 0, 9.9, common.TopUpStatusSuccess)
	assert.Equal(t, int64(wtUSD), paid())
	// Legacy Epay rows without a provider count by Amount.
	wtPaidTopUp(t, u.Id, "", 2, 14, common.TopUpStatusSuccess)
	assert.Equal(t, int64(3*wtUSD), paid())
	// Stripe credits Money × QuotaPerUnit, Creem credits Amount as quota.
	wtPaidTopUp(t, u.Id, PaymentProviderStripe, 99, 1.5, common.TopUpStatusSuccess)
	wtPaidTopUp(t, u.Id, PaymentProviderCreem, 123456, 2, common.TopUpStatusSuccess)
	wtPaidTopUp(t, u.Id, PaymentProviderWaffo, 1, 7, common.TopUpStatusSuccess)
	assert.Equal(t, int64(3*wtUSD+750000+123456+wtUSD), paid())
	// Another user's top-ups never count.
	other := createReserveTestUser(t, 0)
	wtPaidTopUp(t, other.Id, PaymentProviderEpay, 50, 350, common.TopUpStatusSuccess)
	assert.Equal(t, int64(3*wtUSD+750000+123456+wtUSD), paid())
}

func TestWalletTransferRefusedInBatchUpdateMode(t *testing.T) {
	setupWalletTransferTest(t)
	u := wtUser(t, 10*wtUSD, 10)
	common.BatchUpdateEnabled = true
	_, _, err := CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey("bt1"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferUnavailable)
	assert.Equal(t, 10*wtUSD, getUserQuotaFromDB(t, u.Id))
	assert.Empty(t, wtRows(t, u.Id))
}

func TestWalletTransferUsesTheRedisReservation(t *testing.T) {
	setupWalletTransferTest(t)
	useUserCacheMiniRedis(t)
	u := wtUser(t, 10*wtUSD, 10)
	// A relay request has reserved $7 in the cache.
	reserved, err := TryReserveUserQuota(u.Id, 7*wtUSD)
	require.NoError(t, err)
	require.True(t, reserved)
	cached := func() int {
		c, err := GetUserCache(u.Id)
		require.NoError(t, err)
		return c.Quota
	}
	require.Equal(t, 3*wtUSD, cached())

	_, _, err = CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("rd1"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferInsufficient)
	assert.Equal(t, 3*wtUSD, cached())

	// A failed transaction leaves the cache at the database balance (the key is
	// dropped and rebuilt, never topped up).
	walletTransferTestHookAfterDebit = func(tx *gorm.DB) error { return errors.New("boom") }
	_, _, err = CreateWalletTransferOut(u.Id, 2*wtUSD, "matcha-camera", wtKey("rd2"), wtLimits)
	walletTransferTestHookAfterDebit = nil
	require.Error(t, err)
	assert.Equal(t, 3*wtUSD, cached())

	_, _, err = CreateWalletTransferOut(u.Id, 2*wtUSD, "matcha-camera", wtKey("rd3"), wtLimits)
	require.NoError(t, err)
	assert.Equal(t, wtUSD, cached())
	assert.Equal(t, wtUSD, getUserQuotaFromDB(t, u.Id), "database: $10 - relay $7 (persisted directly) - transfer $2")
	// A cache that was filled from the old balance while the reservation
	// missed is dropped after commit and rebuilt from the database.
	w := wtUser(t, 10*wtUSD, 10)
	require.NoError(t, invalidateUserCache(w.Id))
	walletTransferTestHookAfterDebit = func(tx *gorm.DB) error {
		// A concurrent reader fills the cache from the pre-debit balance.
		return populateUserCache(w)
	}
	_, _, err = CreateWalletTransferOut(w.Id, 4*wtUSD, "matcha-camera", wtKey("rd4"), wtLimits)
	walletTransferTestHookAfterDebit = nil
	require.NoError(t, err)
	wc, err := GetUserCache(w.Id)
	require.NoError(t, err)
	assert.Equal(t, 6*wtUSD, wc.Quota)
	assert.Equal(t, 6*wtUSD, getUserQuotaFromDB(t, w.Id))
	// A replay does not touch the cache.
	_, replayed, err := CreateWalletTransferOut(u.Id, 2*wtUSD, "matcha-camera", wtKey("rd3"), wtLimits)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, wtUSD, cached())
}

// S-1 (review 2026-12-05): the user cache key expires (Redis deletes it) after
// the reservation and another request refills it from the pre-debit balance
// before the transfer commits. The reservation is gone; trusting the cache
// after commit let a relay request spend the transferred $4 again and drove
// the database balance to -$4. The key is now dropped after commit.
func TestWalletTransferCacheExpiredDuringTransactionIsDroppedAfterCommit(t *testing.T) {
	setupWalletTransferTest(t)
	useUserCacheMiniRedis(t)
	u := wtUser(t, 10*wtUSD, 10)
	_, err := GetUserCache(u.Id) // the cache holds $10
	require.NoError(t, err)

	walletTransferTestHookAfterDebit = func(tx *gorm.DB) error {
		// Key expiry, then a concurrent reader refills it with the balance it
		// sees before this transaction commits ($10).
		if err := invalidateUserCache(u.Id); err != nil {
			return err
		}
		return populateUserCache(u)
	}
	_, replayed, err := CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("s1"), wtLimits)
	walletTransferTestHookAfterDebit = nil
	require.NoError(t, err)
	require.False(t, replayed)

	assert.Equal(t, 6*wtUSD, getUserQuotaFromDB(t, u.Id))
	c, err := GetUserCache(u.Id)
	require.NoError(t, err)
	assert.Equal(t, 6*wtUSD, c.Quota, "the cache shows the transfer")

	// A relay request for $10 (only $6 left) is refused; nothing goes negative.
	ok, err := TryReserveUserQuota(u.Id, 10*wtUSD)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, 6*wtUSD, getUserQuotaFromDB(t, u.Id))
	ok, err = TryReserveUserQuota(u.Id, 6*wtUSD)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, 0, getUserQuotaFromDB(t, u.Id))
}

// S-1 control: without a refill the cache and the database agree.
func TestWalletTransferCacheMatchesDatabaseWithoutRefill(t *testing.T) {
	setupWalletTransferTest(t)
	useUserCacheMiniRedis(t)
	u := wtUser(t, 10*wtUSD, 10)
	_, err := GetUserCache(u.Id)
	require.NoError(t, err)
	_, _, err = CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("s1c"), wtLimits)
	require.NoError(t, err)
	c, err := GetUserCache(u.Id)
	require.NoError(t, err)
	assert.Equal(t, 6*wtUSD, c.Quota)
	ok, err := TryReserveUserQuota(u.Id, 10*wtUSD)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, 6*wtUSD, getUserQuotaFromDB(t, u.Id))
}

// S-1 control: a refill while the key still exists keeps the cached quota.
func TestWalletTransferCacheRefillWithoutExpiryKeepsReservation(t *testing.T) {
	setupWalletTransferTest(t)
	useUserCacheMiniRedis(t)
	u := wtUser(t, 10*wtUSD, 10)
	_, err := GetUserCache(u.Id)
	require.NoError(t, err)
	walletTransferTestHookAfterDebit = func(tx *gorm.DB) error { return populateUserCache(u) }
	_, _, err = CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("s1d"), wtLimits)
	walletTransferTestHookAfterDebit = nil
	require.NoError(t, err)
	c, err := GetUserCache(u.Id)
	require.NoError(t, err)
	assert.Equal(t, 6*wtUSD, c.Quota)
}

// The same expiry during a transaction that rolls back: adding the
// reservation back to the refilled cache would show $14 for a $10 account.
// The key is dropped instead and rebuilt from the database.
func TestWalletTransferCacheExpiredDuringRollbackIsNotToppedUp(t *testing.T) {
	setupWalletTransferTest(t)
	useUserCacheMiniRedis(t)
	u := wtUser(t, 10*wtUSD, 10)
	_, err := GetUserCache(u.Id)
	require.NoError(t, err)
	walletTransferTestHookAfterDebit = func(tx *gorm.DB) error {
		if err := invalidateUserCache(u.Id); err != nil {
			return err
		}
		if err := populateUserCache(u); err != nil {
			return err
		}
		return errors.New("boom after debit")
	}
	_, _, err = CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("s1r"), wtLimits)
	walletTransferTestHookAfterDebit = nil
	require.Error(t, err)
	assert.Equal(t, 10*wtUSD, getUserQuotaFromDB(t, u.Id))
	c, err := GetUserCache(u.Id)
	require.NoError(t, err)
	assert.Equal(t, 10*wtUSD, c.Quota)
	ok, err := TryReserveUserQuota(u.Id, 10*wtUSD+1)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, 10*wtUSD, getUserQuotaFromDB(t, u.Id))
}

// With Redis, a transfer refused by the rules never reserves from the cache
// and never deletes the key (a refusal costs nothing in cache rebuilds).
func TestWalletTransferRefusalLeavesTheCacheAlone(t *testing.T) {
	setupWalletTransferTest(t)
	useUserCacheMiniRedis(t)
	u := wtUser(t, 10*wtUSD, 2)
	_, err := GetUserCache(u.Id)
	require.NoError(t, err)
	debits := 0
	walletTransferTestHookAfterDebit = func(tx *gorm.DB) error { debits++; return nil }
	_, _, err = CreateWalletTransferOut(u.Id, 3*wtUSD, "matcha-camera", wtKey("pre1"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid)
	_, _, err = CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey("pre2"), WalletTransferLimits{DailyLimitQuota: wtUSD - 1})
	assert.ErrorIs(t, err, ErrWalletTransferDailyLimit)
	walletTransferTestHookAfterDebit = nil
	assert.Zero(t, debits, "refused before any debit")
	n, err := common.RDB.Exists(context.Background(), getUserCacheKey(u.Id)).Result()
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "the cache key was not dropped")
	c, err := GetUserCache(u.Id)
	require.NoError(t, err)
	assert.Equal(t, 10*wtUSD, c.Quota)
}

// S-5 (review 2026-12-05): the reservation missed the cache, and another
// request filled it from the committed balance before the transfer touched it
// again. Applying the debit to the cache after commit counted it twice ($6 in
// the database, $2 in the cache). The key is now dropped instead.
func TestWalletTransferCacheFilledAfterCommitIsNotDebitedTwice(t *testing.T) {
	setupWalletTransferTest(t)
	useUserCacheMiniRedis(t)
	u := wtUser(t, 10*wtUSD, 10)
	require.NoError(t, invalidateUserCache(u.Id))
	walletTransferTestHookAfterCommit = func() {
		_, err := GetUserCache(u.Id) // refill from the committed $6
		require.NoError(t, err)
	}
	_, _, err := CreateWalletTransferOut(u.Id, 4*wtUSD, "matcha-camera", wtKey("s5"), wtLimits)
	walletTransferTestHookAfterCommit = nil
	require.NoError(t, err)
	assert.Equal(t, 6*wtUSD, getUserQuotaFromDB(t, u.Id))
	c, err := GetUserCache(u.Id)
	require.NoError(t, err)
	assert.Equal(t, 6*wtUSD, c.Quota)
}

// S-2 (review 2026-12-05): a discounted Epay order counts at what was paid,
// like the invitation rebate. ¥63 paid at ¥7/$1 for a $10 credit → $9.
func TestWalletTransferDiscountedEpayOrderCountsAtPaidValue(t *testing.T) {
	setupWalletTransferTest(t)
	u := createReserveTestUser(t, 10*wtUSD)
	wtPaidTopUp(t, u.Id, PaymentProviderEpay, 10, 63, common.TopUpStatusSuccess)
	var row TopUp
	require.NoError(t, DB.Where("user_id = ?", u.Id).First(&row).Error)
	require.Equal(t, 9*wtUSD, epayPaidQuota(&row, 10*wtUSD), "the rebate basis")

	a, err := GetWalletTransferAllowance(u.Id, wtLimits)
	require.NoError(t, err)
	assert.Equal(t, int64(9*wtUSD), a.PaidQuota)
	assert.Equal(t, int64(9*wtUSD), a.Available)
	_, _, err = CreateWalletTransferOut(u.Id, 9*wtUSD+1, "matcha-camera", wtKey("s2a"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid)
	_, _, err = CreateWalletTransferOut(u.Id, 9*wtUSD, "matcha-camera", wtKey("s2b"), wtLimits)
	require.NoError(t, err)
	assert.Equal(t, wtUSD, getUserQuotaFromDB(t, u.Id))

	// Never more than credited: overpaying ¥80 for $10 still counts $10.
	v := createReserveTestUser(t, 20*wtUSD)
	wtPaidTopUp(t, v.Id, PaymentProviderEpay, 10, 80, common.TopUpStatusSuccess)
	a, err = GetWalletTransferAllowance(v.Id, wtLimits)
	require.NoError(t, err)
	assert.Equal(t, int64(10*wtUSD), a.PaidQuota)

	// No list price configured: the paid value cannot be computed, nothing counts.
	operation_setting.Price = 0
	a, err = GetWalletTransferAllowance(v.Id, wtLimits)
	require.NoError(t, err)
	assert.Equal(t, int64(0), a.PaidQuota)
}

// Orders since the exact wallet credit is stored: CreditQuota replaces the
// credit computed from Amount or Money, the money paid still caps it.
func TestWalletTransferPaidTotalUsesTheStoredCredit(t *testing.T) {
	setupWalletTransferTest(t)
	oldUnitPrice := setting.StripeUnitPrice
	setting.StripeUnitPrice = 8
	t.Cleanup(func() { setting.StripeUnitPrice = oldUnitPrice })
	for _, tc := range []struct {
		name string
		row  TopUp
		want int64
	}{
		{"epay whole units", TopUp{PaymentProvider: PaymentProviderEpay, Amount: 10, Money: 70, CreditQuota: common.GetPointer(10 * wtUSD)}, 10 * wtUSD},
		{"epay discounted", TopUp{PaymentProvider: PaymentProviderEpay, Amount: 10, Money: 63, CreditQuota: common.GetPointer(10 * wtUSD)}, 9 * wtUSD},
		{"epay part of a unit", TopUp{PaymentProvider: PaymentProviderEpay, Money: 10.5, CreditQuota: common.GetPointer(750000), FractionalUnits: common.GetPointer(1.5)}, 750000},
		{"epay part of a unit, discounted", TopUp{PaymentProvider: PaymentProviderEpay, Money: 7, CreditQuota: common.GetPointer(750000), FractionalUnits: common.GetPointer(1.5)}, wtUSD},
		{"waffo part of a unit", TopUp{PaymentProvider: PaymentProviderWaffo, Money: 1.5, CreditQuota: common.GetPointer(750000), FractionalUnits: common.GetPointer(1.5)}, 750000},
		{"stripe discounted", TopUp{PaymentProvider: PaymentProviderStripe, Amount: 10, Money: 10, CreditQuota: common.GetPointer(10 * wtUSD), CheckoutMoney: common.GetPointer(64.0)}, 8 * wtUSD},
		{"stripe undiscounted", TopUp{PaymentProvider: PaymentProviderStripe, Amount: 10, Money: 10, CreditQuota: common.GetPointer(10 * wtUSD), CheckoutMoney: common.GetPointer(80.0)}, 10 * wtUSD},
		{"stripe before the checkout price was stored", TopUp{PaymentProvider: PaymentProviderStripe, Amount: 10, Money: 10}, 10 * wtUSD},
		{"subscription", TopUp{Money: 70}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := createReserveTestUser(t, 100*wtUSD)
			row := tc.row
			row.UserId, row.TradeNo, row.Status = u.Id, "T"+common.GetRandomString(12), common.TopUpStatusSuccess
			require.NoError(t, DB.Create(&row).Error)
			a, err := GetWalletTransferAllowance(u.Id, wtLimits)
			require.NoError(t, err)
			assert.Equal(t, tc.want, a.PaidQuota)
		})
	}
}

// S-4 (review 2026-12-05): a success row without a provider counts as
// min(Amount × QuotaPerUnit, paid value) and nothing above $10,000. An early
// Creem row (Amount stored as quota: 5,000,000 for $10) used to count as
// $5,000,000.
func TestWalletTransferProviderlessRowsAreBounded(t *testing.T) {
	setupWalletTransferTest(t)
	u := createReserveTestUser(t, 100*wtUSD)
	paid := func() int64 {
		a, err := GetWalletTransferAllowance(u.Id, wtLimits)
		require.NoError(t, err)
		return a.PaidQuota
	}
	wtPaidTopUp(t, u.Id, "", 5_000_000, 9.9, common.TopUpStatusSuccess)
	assert.Equal(t, int64(0), paid(), "above $10,000 per row: not counted")
	_, _, err := CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey("s4a"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid)

	// Within the bound, the paid value still caps it: Amount 9000 for ¥9.8.
	wtPaidTopUp(t, u.Id, "", 9000, 9.8, common.TopUpStatusSuccess)
	assert.Equal(t, int64(700000), paid(), "¥9.8 / ¥7 = $1.40")
	// A legacy Epay row paid at list price counts in full.
	wtPaidTopUp(t, u.Id, "", 2, 14, common.TopUpStatusSuccess)
	assert.Equal(t, int64(700000+2*wtUSD), paid())
	// No money recorded: nothing.
	wtPaidTopUp(t, u.Id, "", 3, 0, common.TopUpStatusSuccess)
	assert.Equal(t, int64(700000+2*wtUSD), paid())
}

func TestWalletTransferRefusesBadInputAndDisabledUsers(t *testing.T) {
	setupWalletTransferTest(t)
	u := wtUser(t, 10*wtUSD, 10)
	for _, tc := range []struct {
		quota int
		dest  string
		key   string
	}{
		{0, "matcha-camera", wtKey("i1")},
		{-1, "matcha-camera", wtKey("i2")},
		{WalletTransferMaxQuota + 1, "matcha-camera", wtKey("i3")},
		{1, "", wtKey("i4")},
		{1, "matcha-camera", "short"},
		{1, "matcha-camera", strings.Repeat("k", 65)},
		{1, "matcha-camera", "has space in the key!!"},
	} {
		_, _, err := CreateWalletTransferOut(u.Id, tc.quota, tc.dest, tc.key, wtLimits)
		assert.ErrorIs(t, err, ErrWalletTransferInvalid, "%+v", tc)
	}
	require.NoError(t, DB.Model(&User{}).Where("id = ?", u.Id).Update("status", common.UserStatusDisabled).Error)
	_, _, err := CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey("i5"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferUserUnavailable)
	_, _, err = CreateWalletTransferOut(999999, wtUSD, "matcha-camera", wtKey("i6"), wtLimits)
	assert.ErrorIs(t, err, ErrWalletTransferUserUnavailable)
	assert.Equal(t, 10*wtUSD, getUserQuotaFromDB(t, u.Id))
	assert.Empty(t, wtRows(t, u.Id))
}

// --- concurrency on a real database with several connections ---

// withWalletTransferDB points DB/LOG_DB at db for the test.
func withWalletTransferDB(t *testing.T, db *gorm.DB, dbType common.DatabaseType) {
	t.Helper()
	oldDB, oldLog := DB, LOG_DB
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(dbType, dbType)
	t.Cleanup(func() {
		DB, LOG_DB = oldDB, oldLog
		common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	})
	require.NoError(t, db.AutoMigrate(&User{}, &TopUp{}, &Log{}, &MatchaWalletTransfer{}))
	for _, table := range []string{"matcha_wallet_transfers", "top_ups", "logs", "users"} {
		require.NoError(t, db.Exec("DELETE FROM "+table).Error)
	}
}

func runWalletTransferRaces(t *testing.T) {
	t.Helper()
	setWalletTransferTestUnits(t)
	resetBatchUpdateTestState(t)
	_, priv, _ := ed25519.GenerateKey(nil)
	setWalletTransferSigningKey(priv)
	t.Cleanup(func() { setWalletTransferSigningKey(nil) })

	// 1. Different keys racing for the same money: balance $5, paid $5,
	// 24 requests of $1 → exactly 5 succeed.
	u := createReserveTestUser(t, 5*wtUSD)
	wtPaidTopUp(t, u.Id, PaymentProviderEpay, 5, 35, common.TopUpStatusSuccess)
	var ok, refused atomic.Int64
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := CreateWalletTransferOut(u.Id, wtUSD, "matcha-camera", wtKey(fmt.Sprintf("race%d", i)), wtLimits)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrWalletTransferInsufficient), errors.Is(err, ErrWalletTransferExceedsPaid):
				refused.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int64(5), ok.Load())
	assert.Equal(t, int64(19), refused.Load())
	assert.Equal(t, 0, getUserQuotaFromDB(t, u.Id))
	assert.Len(t, wtRows(t, u.Id), 5)

	// 2. The same key sent 16 times at once (client retries racing the first
	// attempt) → one debit, everyone gets the same transfer.
	v := createReserveTestUser(t, 10*wtUSD)
	wtPaidTopUp(t, v.Id, PaymentProviderEpay, 10, 70, common.TopUpStatusSuccess)
	ids := make(chan string, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr, _, err := CreateWalletTransferOut(v.Id, 3*wtUSD, "matcha-camera", wtKey("same"), wtLimits)
			if err != nil {
				t.Errorf("same-key request failed: %v", err)
				return
			}
			ids <- tr.TransferId
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	assert.Len(t, seen, 1, "all requests saw the same transfer")
	assert.Equal(t, 7*wtUSD, getUserQuotaFromDB(t, v.Id))
	assert.Len(t, wtRows(t, v.Id), 1)

	// 3 and 4 race each limit on its own (review 2026-12-05, S-6). In 1 the
	// balance equals the paid total, so the guarded UPDATE alone would hold
	// it; here only the user row lock keeps the paid total and the daily
	// limit, which are sums read before the debit.
	race := func(userId int, n int, limits WalletTransferLimits, tag string) (succeeded int64) {
		var ok atomic.Int64
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := CreateWalletTransferOut(userId, wtUSD, "matcha-camera", wtKey(fmt.Sprintf("%s%d", tag, i)), limits)
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, ErrWalletTransferInsufficient), errors.Is(err, ErrWalletTransferExceedsPaid), errors.Is(err, ErrWalletTransferDailyLimit):
				default:
					t.Errorf("%s: unexpected error: %v", tag, err)
				}
			}()
		}
		wg.Wait()
		return ok.Load()
	}

	// 3. Only the paid total limits: balance $100 (mostly free), paid $5,
	// daily limit $50, 32 requests of $1 → exactly 5 succeed.
	pa := createReserveTestUser(t, 100*wtUSD)
	wtPaidTopUp(t, pa.Id, PaymentProviderEpay, 5, 35, common.TopUpStatusSuccess)
	okA := race(pa.Id, 32, wtLimits, "paidrace")
	assert.Equal(t, int64(5), okA, "transferred no more than the $5 paid")
	assert.Len(t, wtRows(t, pa.Id), int(okA))
	assert.Equal(t, (100-int(okA))*wtUSD, getUserQuotaFromDB(t, pa.Id))

	// 4. Only the daily limit limits: balance $100, paid $100, daily limit $3,
	// 32 requests of $1 → exactly 3 succeed.
	da := createReserveTestUser(t, 100*wtUSD)
	wtPaidTopUp(t, da.Id, PaymentProviderEpay, 100, 700, common.TopUpStatusSuccess)
	okB := race(da.Id, 32, WalletTransferLimits{DailyLimitQuota: 3 * wtUSD}, "dayrace")
	assert.Equal(t, int64(3), okB, "transferred no more than the $3 daily limit")
	assert.Len(t, wtRows(t, da.Id), int(okB))
	assert.Equal(t, (100-int(okB))*wtUSD, getUserQuotaFromDB(t, da.Id))
}

func TestWalletTransferRacesOnFileSQLite(t *testing.T) {
	dir := t.TempDir()
	// The production DSN parameters (common.sqliteConcurrencyParams).
	dsn := filepath.Join(dir, "wt.db") + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = sqlDB.Close() })
	withWalletTransferDB(t, db, common.DatabaseTypeSQLite)
	runWalletTransferRaces(t)
}

// Set MATCHA_TEST_POSTGRES_DSN / MATCHA_TEST_MYSQL_DSN to run the same races
// against a throwaway PostgreSQL / MySQL (see docs/matcha/wallet-transfer.md).
func TestWalletTransferRacesOnPostgres(t *testing.T) {
	dsn := os.Getenv("MATCHA_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MATCHA_TEST_POSTGRES_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	withWalletTransferDB(t, db, common.DatabaseTypePostgreSQL)
	runWalletTransferRaces(t)
}

func TestWalletTransferRacesOnMySQL(t *testing.T) {
	dsn := os.Getenv("MATCHA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("MATCHA_TEST_MYSQL_DSN not set")
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	withWalletTransferDB(t, db, common.DatabaseTypeMySQL)
	runWalletTransferRaces(t)
}

func TestParseWalletTransferSigningKey(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	for _, raw := range []string{pemText, base64.StdEncoding.EncodeToString(priv.Seed()), base64.RawURLEncoding.EncodeToString(priv.Seed())} {
		key, err := ParseWalletTransferSigningKey(raw)
		require.NoError(t, err)
		assert.Equal(t, priv, key)
	}
	_, err = ParseWalletTransferSigningKey(base64.StdEncoding.EncodeToString(priv.Seed()[:31]))
	assert.Error(t, err)
	_, err = ParseWalletTransferSigningKey("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----")
	assert.Error(t, err)
	_, err = ParseWalletTransferSigningKey("not a key !!")
	assert.Error(t, err)
}
