package model

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Fork tests for tips (matcha_wallet_tip.go), each on SQLite, PostgreSQL and
// MySQL (forEachMatchaTestDB). One USD is 500000 quota.

var tipTestLimits = WalletTipLimits{
	MinQuota: wtUSD / 10, MaxQuota: 5 * wtUSD,
	DailyQuota: 10 * wtUSD, MonthlyQuota: 50 * wtUSD, PayeeDailyQuota: 50 * wtUSD,
	PaidHoldSeconds: 72 * 60 * 60,
}

// looseTipLimits leaves only balance, paid quota and the pair limit in force.
var looseTipLimits = WalletTipLimits{
	MinQuota: 1, MaxQuota: 1000 * wtUSD, DailyQuota: 1000 * wtUSD, MonthlyQuota: 1000 * wtUSD, PayeeDailyQuota: 1000 * wtUSD,
	PaidHoldSeconds: 72 * 60 * 60,
}

type tipAccount struct {
	Id       int
	PublicId string
}

func forEachTipTestDB(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	setWalletTransferTestUnits(t)
	resetBatchUpdateTestState(t)
	forEachMatchaTestDB(t, fn)
}

// newTipAccount makes an account with a balance, of which paidUSD were paid
// for at list price daysAgo days ago.
func newTipAccount(t *testing.T, balance int, paidUSD int64, daysAgo int) tipAccount {
	t.Helper()
	user := createReserveTestUser(t, balance)
	if paidUSD > 0 {
		at := common.GetTimestamp() - int64(daysAgo)*24*60*60
		require.NoError(t, DB.Create(&TopUp{
			UserId: user.Id, Amount: paidUSD, Money: float64(paidUSD) * 7, TradeNo: "T" + common.GetRandomString(12),
			PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay, CreateTime: at, CompleteTime: at, Status: common.TopUpStatusSuccess,
		}).Error)
	}
	publicId, err := EnsureMatchaPublicId(user.Id)
	require.NoError(t, err)
	return tipAccount{user.Id, publicId}
}

func newTipTestJti() string { return "tv_" + common.GetRandomString(20) }

func tipOrderFor(payer, payee tipAccount, quota int, key string) WalletTipOrder {
	return WalletTipOrder{PayerId: payer.Id, PayeeId: payee.Id, Quota: quota, IdempotencyKey: wtKey(key), Voucher: WalletTipVoucher{
		Jti: newTipTestJti(), Payer: payer.PublicId, Payee: payee.PublicId,
		PetId: "pet_abcdefghijkl", PetVersion: 3, PetName: "小抹茶", AuthorName: "抹茶画师",
	}}
}

func tipTestRows(t *testing.T) []MatchaWalletTip {
	t.Helper()
	var rows []MatchaWalletTip
	require.NoError(t, DB.Order("id").Find(&rows).Error)
	return rows
}

func tipAvailable(t *testing.T, account tipAccount) int64 {
	t.Helper()
	allowance, err := GetWalletTipAllowance(account.Id, tipTestLimits)
	require.NoError(t, err)
	return allowance.Available()
}

func setTipHook(t *testing.T, hook func(step string) error) {
	t.Helper()
	walletTipTestHook = hook
	t.Cleanup(func() { walletTipTestHook = nil })
}

func TestWalletTipMovesQuotaOnceAndRecordsIt(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, payee := newTipAccount(t, 10*wtUSD, 10, 4), newTipAccount(t, wtUSD, 0, 0)
		order := tipOrderFor(payer, payee, 3*wtUSD, "a")
		tip, replayed, err := CreateWalletTip(order, tipTestLimits)
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Regexp(t, `^tip_[a-z2-7]{20}$`, tip.TipId)
		assert.Equal(t, 7*wtUSD, getUserQuotaFromDB(t, payer.Id))
		assert.Equal(t, 4*wtUSD, getUserQuotaFromDB(t, payee.Id))

		rows := tipTestRows(t)
		require.Len(t, rows, 1)
		row := rows[0]
		assert.Equal(t, MatchaWalletTip{
			Id: row.Id, TipId: tip.TipId, PayerId: payer.Id, PayeeId: payee.Id, IdempotencyKey: wtKey("a"), VoucherJti: order.Voucher.Jti,
			Quota: 3 * wtUSD, QuotaPerUnit: wtUSD, PetId: "pet_abcdefghijkl", PetVersion: 3, PetName: "小抹茶", AuthorName: "抹茶画师",
			PayerBalanceBefore: 10 * wtUSD, PayeeBalanceBefore: wtUSD, Status: WalletTipStatusSuccess, CreatedAt: row.CreatedAt,
		}, row)

		// Retries give the same tip, also after the voucher is spent.
		for range 3 {
			again, replayed, err := CreateWalletTip(order, tipTestLimits)
			require.NoError(t, err)
			assert.True(t, replayed)
			assert.Equal(t, tip.TipId, again.TipId)
		}
		// The same key for anything else is a conflict.
		for name, change := range map[string]func(*WalletTipOrder){
			"amount": func(o *WalletTipOrder) { o.Quota++ },
			"pet":    func(o *WalletTipOrder) { o.Voucher.PetId = "pet_lkjihgfedcba" },
			"author": func(o *WalletTipOrder) {
				other := newTipAccount(t, 0, 0, 0)
				o.PayeeId, o.Voucher.Payee = other.Id, other.PublicId
			},
		} {
			changed := order
			change(&changed)
			_, _, err = CreateWalletTip(changed, tipTestLimits)
			assert.ErrorIs(t, err, ErrWalletTipIdempotency, name)
		}
		// Another key with the same voucher is refused.
		reused := order
		reused.IdempotencyKey = wtKey("b")
		_, _, err = CreateWalletTip(reused, tipTestLimits)
		assert.ErrorIs(t, err, ErrWalletTipVoucherUsed)
		assert.Equal(t, 7*wtUSD, getUserQuotaFromDB(t, payer.Id))
		assert.Equal(t, 4*wtUSD, getUserQuotaFromDB(t, payee.Id))
		assert.Len(t, tipTestRows(t), 1)

		// One usage log line each; the author's has nothing about the payer.
		var lines []Log
		require.NoError(t, LOG_DB.Where("type = ?", LogTypeManage).Find(&lines).Error)
		require.Len(t, lines, 2)
		for _, line := range lines {
			assert.Equal(t, tip.TipId, line.RequestId)
			assert.Contains(t, line.Content, "小抹茶")
			if line.UserId == payee.Id {
				payerName, err := GetUsernameById(payer.Id, false)
				require.NoError(t, err)
				everything := line.Content + line.Other + line.Username + line.Ip
				assert.NotContains(t, everything, payerName)
				assert.NotContains(t, everything, payer.PublicId)
				assert.NotContains(t, everything, order.Voucher.Jti)
				assert.NotContains(t, everything, wtKey("a"))
			} else {
				assert.Equal(t, payer.Id, line.UserId)
				assert.NotContains(t, line.Content+line.Other, payee.PublicId)
			}
		}
	})
}

// Every step of the transaction fails once: nothing may have moved, and the
// same request succeeds afterwards.
func TestWalletTipRollsBackAfterEveryStep(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, payee := newTipAccount(t, 10*wtUSD, 10, 4), newTipAccount(t, wtUSD, 0, 0)
		order := tipOrderFor(payer, payee, 2*wtUSD, "step")
		seen := map[string]bool{}
		for _, fail := range []string{"locked", "checked", "debited", "credited", "recorded"} {
			setTipHook(t, func(step string) error {
				seen[step] = true
				if step == fail {
					return errors.New("injected after " + step)
				}
				return nil
			})
			_, _, err := CreateWalletTip(order, tipTestLimits)
			require.ErrorContains(t, err, "injected after "+fail)
			assert.Equal(t, 10*wtUSD, getUserQuotaFromDB(t, payer.Id), fail)
			assert.Equal(t, wtUSD, getUserQuotaFromDB(t, payee.Id), fail)
			assert.Empty(t, tipTestRows(t), fail)
		}
		assert.Len(t, seen, 5)
		walletTipTestHook = nil
		tip, replayed, err := CreateWalletTip(order, tipTestLimits)
		require.NoError(t, err)
		assert.False(t, replayed)

		for _, fail := range []string{"debited", "credited", "reversed"} {
			setTipHook(t, func(step string) error {
				if step == fail {
					return errors.New("injected after " + step)
				}
				return nil
			})
			_, err := ReverseWalletTip(tip.TipId, 1, common.RoleRootUser, "测试")
			require.ErrorContains(t, err, "injected after "+fail)
			assert.Equal(t, 8*wtUSD, getUserQuotaFromDB(t, payer.Id), fail)
			assert.Equal(t, 3*wtUSD, getUserQuotaFromDB(t, payee.Id), fail)
			assert.Equal(t, WalletTipStatusSuccess, tipTestRows(t)[0].Status, fail)
		}
	})
}

// The statements that move a tip hold on their own, without the checks that
// normally run before them.
func TestWalletTipStatementsKeepBalancesInBounds(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		short, full := errors.New("short"), errors.New("full")
		for _, c := range []struct {
			name               string
			from, to, quota    int
			err                error
			fromAfter, toAfter int
		}{
			{"one more than the balance", wtUSD, 0, wtUSD + 1, short, wtUSD, 0},
			{"no balance", 0, 0, 1, short, 0, 0},
			{"negative balance", -wtUSD, 0, 1, short, -wtUSD, 0},
			{"the whole balance", wtUSD, 0, wtUSD, nil, 0, wtUSD},
			{"one more than fits", wtUSD, common.MaxWalletQuota, 1, full, wtUSD, common.MaxWalletQuota},
			{"just fits", wtUSD, common.MaxWalletQuota - 1, 1, nil, wtUSD - 1, common.MaxWalletQuota},
		} {
			from, to := createReserveTestUser(t, c.from), createReserveTestUser(t, c.to)
			err := DB.Transaction(func(tx *gorm.DB) error {
				return moveWalletTipQuota(tx, from.Id, to.Id, c.quota, short, full)
			})
			assert.Equal(t, c.err, err, c.name)
			assert.Equal(t, c.fromAfter, getUserQuotaFromDB(t, from.Id), c.name)
			assert.Equal(t, c.toAfter, getUserQuotaFromDB(t, to.Id), c.name)
		}
	})
}

// raceTips runs the orders at the same time and counts the outcomes.
func raceTips(t *testing.T, orders []WalletTipOrder, limits WalletTipLimits, refusals ...error) (made, replays int64, ids map[string]bool) {
	t.Helper()
	var created, replayed atomic.Int64
	var mu sync.Mutex
	ids = map[string]bool{}
	var wg sync.WaitGroup
	for _, order := range orders {
		wg.Go(func() {
			tip, again, err := CreateWalletTip(order, limits)
			if err != nil {
				for _, refusal := range refusals {
					if errors.Is(err, refusal) {
						return
					}
				}
				t.Errorf("unexpected error: %v", err)
				return
			}
			if again {
				replayed.Add(1)
			} else {
				created.Add(1)
			}
			mu.Lock()
			ids[tip.TipId] = true
			mu.Unlock()
		})
	}
	wg.Wait()
	return created.Load(), replayed.Load(), ids
}

func TestWalletTipRaces(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		quotaOf := func(accounts ...tipAccount) (sum int) {
			for _, account := range accounts {
				sum += getUserQuotaFromDB(t, account.Id)
			}
			return sum
		}
		authors := make([]tipAccount, 10)
		for i := range authors {
			authors[i] = newTipAccount(t, 0, 0, 0)
		}
		repeat := func(payer tipAccount, n int, tag string, payees []tipAccount) []WalletTipOrder {
			orders := make([]WalletTipOrder, n)
			for i := range orders {
				orders[i] = tipOrderFor(payer, payees[i%len(payees)], wtUSD, fmt.Sprintf("%s%d", tag, i))
			}
			return orders
		}

		// 100 times the same request.
		same := newTipAccount(t, 10*wtUSD, 10, 4)
		order := tipOrderFor(same, authors[0], wtUSD, "same")
		orders := make([]WalletTipOrder, 100)
		for i := range orders {
			orders[i] = order
		}
		made, replays, ids := raceTips(t, orders, tipTestLimits)
		assert.Equal(t, []int64{1, 99}, []int64{made, replays})
		assert.Len(t, ids, 1)
		assert.Equal(t, 9*wtUSD, quotaOf(same))
		assert.Equal(t, wtUSD, quotaOf(authors[0]))

		// 100 different requests, each limit on its own: exactly 3 succeed.
		for name, c := range map[string]struct {
			balance int
			paid    int64
			payees  []tipAccount
			limits  func(*WalletTipLimits)
			refusal error
		}{
			"balance": {3*wtUSD + wtUSD/2, 100, authors, func(*WalletTipLimits) {}, ErrWalletTipInsufficient},
			"paid":    {100 * wtUSD, 3, authors, func(*WalletTipLimits) {}, ErrWalletTipExceedsPaid},
			"daily":   {100 * wtUSD, 100, authors, func(l *WalletTipLimits) { l.DailyQuota = 3 * wtUSD }, ErrWalletTipDailyLimit},
			"month":   {100 * wtUSD, 100, authors, func(l *WalletTipLimits) { l.MonthlyQuota = 3 * wtUSD }, ErrWalletTipMonthlyLimit},
			"pair":    {100 * wtUSD, 100, authors[:1], func(*WalletTipLimits) {}, ErrWalletTipPairLimit},
		} {
			payer := newTipAccount(t, c.balance, c.paid, 4)
			limits := looseTipLimits
			c.limits(&limits)
			before := quotaOf(authors...)
			made, _, _ := raceTips(t, repeat(payer, 100, name, c.payees), limits, c.refusal)
			assert.Equal(t, int64(3), made, name)
			assert.Equal(t, c.balance-3*wtUSD, quotaOf(payer), name)
			assert.Equal(t, before+3*wtUSD, quotaOf(authors...), name)
		}

		// Many payers, one author with a daily limit of $3.
		star := newTipAccount(t, 0, 0, 0)
		orders = nil
		for i := range 40 {
			orders = append(orders, tipOrderFor(newTipAccount(t, wtUSD, 1, 4), star, wtUSD, fmt.Sprintf("star%d", i)))
		}
		limits := looseTipLimits
		limits.PayeeDailyQuota = 3 * wtUSD
		made, _, _ = raceTips(t, orders, limits, ErrWalletTipPayeeLimit)
		assert.Equal(t, int64(3), made)
		assert.Equal(t, 3*wtUSD, quotaOf(star))

		// One voucher, 40 different keys.
		payer := newTipAccount(t, 50*wtUSD, 50, 4)
		orders = repeat(payer, 40, "voucher", authors[1:2])
		for i := range orders {
			orders[i].Voucher.Jti = orders[0].Voucher.Jti
		}
		made, _, _ = raceTips(t, orders, looseTipLimits, ErrWalletTipVoucherUsed)
		assert.Equal(t, int64(1), made)
		assert.Equal(t, 49*wtUSD, quotaOf(payer))

		// Accounts tipping each other in both directions: no deadlock, and all
		// tips within the pair limit succeed.
		a, b := newTipAccount(t, 20*wtUSD, 20, 4), newTipAccount(t, 20*wtUSD, 20, 4)
		done := make(chan struct{})
		go func() {
			defer close(done)
			orders := append(repeat(a, 3, "ab", []tipAccount{b}), repeat(b, 3, "ba", []tipAccount{a})...)
			made, _, _ = raceTips(t, orders, looseTipLimits)
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("tips in both directions block each other")
		}
		assert.Equal(t, int64(6), made)
		assert.Equal(t, 40*wtUSD, quotaOf(a, b))
	})
}

// A paid top-up updates the payer, then the inviter. Tips between the two in
// both directions must not make either side fail.
func TestWalletTipAndTopUpOfAnInvitedAccount(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		setAffRebateTestGlobals(t, 10)
		operation_setting.Price = 7
		for round := range 12 {
			a, b := newTipAccount(t, 9*wtUSD, 9, 4), newTipAccount(t, 9*wtUSD, 9, 4)
			invited, inviter := b, a // the inviter has the lower id, as usual
			if round%3 == 0 {
				invited, inviter = a, b
			}
			require.NoError(t, DB.Model(&User{}).Where("id = ?", invited.Id).Update("inviter_id", inviter.Id).Error)
			tradeNo := "D" + common.GetRandomString(14)
			require.NoError(t, DB.Create(&TopUp{UserId: invited.Id, Amount: 10, Money: 70, TradeNo: tradeNo, PaymentMethod: "alipay",
				PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusPending}).Error)
			var wg sync.WaitGroup
			wg.Go(func() {
				_, err := RechargeEpay(tradeNo, "alipay", "127.0.0.1")
				assert.NoError(t, err)
			})
			for i := range 3 {
				wg.Go(func() {
					_, _, err := CreateWalletTip(tipOrderFor(invited, inviter, wtUSD, fmt.Sprintf("up%d-%d", round, i)), tipTestLimits)
					assert.NoError(t, err)
				})
				wg.Go(func() {
					_, _, err := CreateWalletTip(tipOrderFor(inviter, invited, wtUSD, fmt.Sprintf("down%d-%d", round, i)), tipTestLimits)
					assert.NoError(t, err)
				})
			}
			wg.Wait()
			assert.Equal(t, 28*wtUSD, getUserQuotaFromDB(t, invited.Id)+getUserQuotaFromDB(t, inviter.Id))
		}
	})
}

// A request that fails while a tip with its key exists reports that tip
// instead of the failure.
func TestWalletTipFailureWithAnExistingTipIsAReplay(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, author := newTipAccount(t, 10*wtUSD, 10, 4), newTipAccount(t, 0, 0, 0)
		order := tipOrderFor(payer, author, wtUSD, "lost")
		first, _, err := CreateWalletTip(order, tipTestLimits)
		require.NoError(t, err)
		setTipHook(t, func(string) error { return errors.New("connection lost") })
		again, replayed, err := CreateWalletTip(order, tipTestLimits)
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, first.TipId, again.TipId)
		assert.Equal(t, 9*wtUSD, getUserQuotaFromDB(t, payer.Id))
	})
}

// Random tips, retries, reversals, freezes, transfers out and model spending
// at the same time: whatever happens, no quota appears or disappears, no
// balance goes below zero and nobody gives away more than they paid.
func TestWalletTipRandomTrafficKeepsTheSum(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		_, priv, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		setWalletTransferSigningKey(priv)
		t.Cleanup(func() { setWalletTransferSigningKey(nil) })

		accounts := make([]tipAccount, 6)
		for i := range accounts {
			accounts[i] = newTipAccount(t, 6*wtUSD, 4, 4) // $2 of it free
		}
		var spent, transferred atomic.Int64
		var wg sync.WaitGroup
		for worker := range 12 {
			random := rand.New(rand.NewPCG(20261222, uint64(worker)))
			wg.Go(func() {
				var last WalletTipOrder
				for i := range 12 {
					from, to := accounts[random.IntN(len(accounts))], accounts[random.IntN(len(accounts))]
					quota := 1 + random.IntN(wtUSD)
					var err error
					switch pick := random.IntN(10); {
					case pick < 5 && from != to:
						last = tipOrderFor(from, to, quota, fmt.Sprintf("r%d-%d", worker, i))
						_, _, err = CreateWalletTip(last, looseTipLimits)
					case pick < 6 && last.Quota > 0:
						_, _, err = CreateWalletTip(last, looseTipLimits)
					case pick < 7:
						var tips []MatchaWalletTip
						if DB.Where("payer_id = ?", from.Id).Limit(1).Find(&tips); len(tips) == 1 {
							_, err = ReverseWalletTip(tips[0].TipId, 1, common.RoleRootUser, "随机")
						}
					case pick < 8:
						if _, _, err = CreateWalletTransferOut(from.Id, quota, "matcha-camera", wtKey(fmt.Sprintf("t%d-%d", worker, i)), wtLimits); err == nil {
							transferred.Add(int64(quota))
						}
					default:
						// A model request: reserve, then count the usage.
						var reserved bool
						if reserved, err = TryReserveUserQuota(from.Id, quota/4+1); reserved {
							UpdateUserUsedQuotaAndRequestCount(from.Id, quota/4+1)
							spent.Add(int64(quota/4 + 1))
						}
					}
					if err != nil && !knownTipRefusal(err) {
						t.Errorf("unexpected error: %v", err)
					}
				}
			})
		}
		wg.Wait()

		var total, tipped int64
		for _, account := range accounts {
			quota := getUserQuotaFromDB(t, account.Id)
			assert.GreaterOrEqual(t, quota, 0)
			total += int64(quota)
			sent, err := walletTipNetSentTx(DB, account.Id)
			require.NoError(t, err)
			tipped += sent
			out, err := walletTransferSumTx(DB, account.Id, 0)
			require.NoError(t, err)
			assert.LessOrEqual(t, sent+out, int64(4*wtUSD), "no more than what was paid left the account")
		}
		assert.Equal(t, int64(len(accounts)*6*wtUSD), total+spent.Load()+transferred.Load())
		assert.Positive(t, tipped, "some tips went through")
		t.Logf("tipped %d, transferred %d, spent %d, rows %d", tipped, transferred.Load(), spent.Load(), len(tipTestRows(t)))
	})
}

func knownTipRefusal(err error) bool {
	for _, known := range []error{
		ErrWalletTipInsufficient, ErrWalletTipExceedsPaid, ErrWalletTipPairLimit, ErrWalletTipAlreadyReversed, ErrWalletTipNothingToReverse,
		ErrWalletTransferInsufficient, ErrWalletTransferExceedsPaid,
	} {
		if errors.Is(err, known) {
			return true
		}
	}
	return false
}

// Free quota from every source raises the balance but never what may be
// tipped or, once tips are involved, transferred out.
func TestWalletTipFreeQuotaIsNeverTippable(t *testing.T) {
	sources := map[string]func(t *testing.T, account tipAccount){
		"check-in": func(t *testing.T, account tipAccount) {
			setting := operation_setting.GetCheckinSetting()
			old := *setting
			t.Cleanup(func() { *setting = old })
			*setting = operation_setting.CheckinSetting{Enabled: true, MinQuota: 5 * wtUSD, MaxQuota: 5 * wtUSD}
			_, err := UserCheckin(account.Id)
			require.NoError(t, err)
		},
		"redemption code": func(t *testing.T, account tipAccount) {
			code := &Redemption{Key: common.GetRandomString(32), Name: "test", Status: common.RedemptionCodeStatusEnabled, Quota: 5 * wtUSD}
			require.NoError(t, code.Insert())
			_, err := Redeem(code.Key, account.Id)
			require.NoError(t, err)
		},
		"invitation reward": func(t *testing.T, account tipAccount) {
			old := common.QuotaForInviter
			t.Cleanup(func() { common.QuotaForInviter = old })
			common.QuotaForInviter = 5 * wtUSD
			require.NoError(t, inviteUser(account.Id))
			require.NoError(t, (&User{Id: account.Id}).TransferAffQuotaToQuota(5*wtUSD))
		},
		"top-up rebate": func(t *testing.T, account tipAccount) {
			setAffRebateTestGlobals(t, 50)
			invited := createReserveTestUser(t, 0)
			require.NoError(t, DB.Model(&User{}).Where("id = ?", invited.Id).Update("inviter_id", account.Id).Error)
			require.NoError(t, DB.Create(&TopUp{UserId: invited.Id, Amount: 10, Money: 50, TradeNo: "R" + common.GetRandomString(12),
				PaymentMethod: "alipay", PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusPending}).Error)
			var topUp TopUp
			require.NoError(t, DB.Where("user_id = ?", invited.Id).First(&topUp).Error)
			_, err := RechargeEpay(topUp.TradeNo, "alipay", "127.0.0.1")
			require.NoError(t, err)
			require.NoError(t, (&User{Id: account.Id}).TransferAffQuotaToQuota(5*wtUSD))
		},
		"administrator": func(t *testing.T, account tipAccount) {
			_, err := AdjustUserQuota(account.Id, common.RoleRootUser, "add", 5*wtUSD)
			require.NoError(t, err)
		},
		"refund to balance": func(t *testing.T, account tipAccount) {
			// A refunded task gives back quota and lowers the usage counter,
			// here below zero.
			require.NoError(t, IncreaseUserQuota(account.Id, 5*wtUSD, true))
			UpdateUserUsedQuota(account.Id, -5*wtUSD)
		},
		"received tip": func(t *testing.T, account tipAccount) {
			giver := newTipAccount(t, 5*wtUSD, 5, 4)
			_, _, err := CreateWalletTip(tipOrderFor(giver, account, 5*wtUSD, "gift"), tipTestLimits)
			require.NoError(t, err)
		},
		"unpaid order": func(t *testing.T, account tipAccount) {
			require.NoError(t, IncreaseUserQuota(account.Id, 5*wtUSD, true))
			for _, status := range []string{common.TopUpStatusPending, common.TopUpStatusFailed, common.TopUpStatusExpired} {
				require.NoError(t, DB.Create(&TopUp{UserId: account.Id, Amount: 5, Money: 35, TradeNo: "U" + common.GetRandomString(12),
					PaymentProvider: PaymentProviderEpay, Status: status}).Error)
			}
		},
	}
	forEachTipTestDB(t, func(t *testing.T) {
		author := newTipAccount(t, 0, 0, 0)
		for name, give := range sources {
			t.Run(name, func(t *testing.T) {
				free := newTipAccount(t, 0, 0, 0)
				paid := newTipAccount(t, 2*wtUSD, 2, 4)
				give(t, free)
				give(t, paid)
				assert.GreaterOrEqual(t, getUserQuotaFromDB(t, free.Id), 5*wtUSD, "the source really adds quota")
				assert.Zero(t, tipAvailable(t, free))
				assert.Equal(t, int64(2*wtUSD), tipAvailable(t, paid), "only what was paid")
				_, _, err := CreateWalletTip(tipOrderFor(free, author, wtUSD, "free"), tipTestLimits)
				assert.ErrorIs(t, err, ErrWalletTipExceedsPaid)
				_, _, err = CreateWalletTip(tipOrderFor(paid, author, 2*wtUSD+1, "paid"), tipTestLimits)
				assert.ErrorIs(t, err, ErrWalletTipExceedsPaid)
			})
		}

		t.Run("trial pack bonus", func(t *testing.T) {
			setAffRebateTestGlobals(t, 0)
			operation_setting.Price = 7
			setting := operation_setting.GetMatchaTrialPackSetting()
			t.Cleanup(func() {
				setTrialPackOptions(t, map[string]string{"enabled": fmt.Sprint(setting.Enabled), "pay_amount": fmt.Sprint(setting.PayAmount),
					"credit_amount": fmt.Sprint(setting.CreditAmount), "daily_limit": fmt.Sprint(setting.DailyLimit)})
			})
			setTrialPackOptions(t, map[string]string{"enabled": "true", "pay_amount": "1", "credit_amount": "2", "daily_limit": "30"})
			buyer := newTipAccount(t, 0, 0, 0)
			topUp, err := newTrialOrder(t, buyer.Id, TrialPackTradeNoPrefix+common.GetRandomString(10))
			require.NoError(t, err)
			_, err = RechargeEpay(topUp.TradeNo, "alipay", "127.0.0.1")
			require.NoError(t, err)
			assert.Equal(t, 2*wtUSD, getUserQuotaFromDB(t, buyer.Id), "paid $1 and got $1 on top")
			assert.Zero(t, tipAvailable(t, buyer), "the holding time runs")
			require.NoError(t, DB.Model(&TopUp{}).Where("user_id = ?", buyer.Id).Update("complete_time", common.GetTimestamp()-72*60*60-1).Error)
			assert.Equal(t, int64(wtUSD), tipAvailable(t, buyer))
		})
	})
}

// What lowers the allowance: usage, transfers, tips and subscriptions bought
// with balance. The holding time counts from payment.
func TestWalletTipAllowance(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		author := newTipAccount(t, 0, 0, 0)
		account := newTipAccount(t, 30*wtUSD, 10, 4)
		assert.Equal(t, int64(10*wtUSD), tipAvailable(t, account))

		UpdateUserUsedQuota(account.Id, wtUSD)
		assert.Equal(t, int64(9*wtUSD), tipAvailable(t, account), "usage")

		require.NoError(t, DB.Create(&MatchaWalletTransfer{TransferId: "wt_" + common.GetRandomString(10), UserId: account.Id, IdempotencyKey: wtKey("w"),
			Quota: wtUSD, Status: WalletTransferStatusSuccess, CreatedAt: 1}).Error)
		assert.Equal(t, int64(8*wtUSD), tipAvailable(t, account), "transfer out")

		tip, _, err := CreateWalletTip(tipOrderFor(account, author, 2*wtUSD, "x"), tipTestLimits)
		require.NoError(t, err)
		assert.Equal(t, int64(6*wtUSD), tipAvailable(t, account), "tip")

		plan := &SubscriptionPlan{Title: "test", PriceAmount: 1.5, DurationUnit: SubscriptionDurationMonth, DurationValue: 1, Enabled: true, TotalAmount: wtUSD}
		require.NoError(t, DB.Create(plan).Error)
		require.NoError(t, PurchaseSubscriptionWithBalance(account.Id, plan.Id))
		assert.Equal(t, int64(9*wtUSD/2), tipAvailable(t, account), "subscription paid from the balance")
		// An order without the charged amount is priced again.
		require.NoError(t, DB.Model(&SubscriptionOrder{}).Where("user_id = ?", account.Id).Update("provider_payload", "").Error)
		assert.Equal(t, int64(9*wtUSD/2), tipAvailable(t, account))

		_, err = ReverseWalletTip(tip.TipId, 1, common.RoleRootUser, "测试")
		require.NoError(t, err)
		assert.Equal(t, int64(13*wtUSD/2), tipAvailable(t, account), "a reversed tip can be given again")

		// Refunded order: no longer successful, so no longer paid.
		require.NoError(t, DB.Model(&TopUp{}).Where("user_id = ?", account.Id).Update("status", "refunded").Error)
		allowance, err := GetWalletTipAllowance(account.Id, tipTestLimits)
		require.NoError(t, err)
		assert.Negative(t, allowance.PaidLeft)
		assert.Zero(t, allowance.Available())

		hold := newTipAccount(t, 10*wtUSD, 10, 0)
		now := common.GetTimestamp()
		setTimes := func(create, complete int64) {
			require.NoError(t, DB.Model(&TopUp{}).Where("user_id = ?", hold.Id).Updates(map[string]any{"create_time": create, "complete_time": complete}).Error)
		}
		assert.Zero(t, tipAvailable(t, hold), "paid just now")
		setTimes(now-100*60*60, now-72*60*60+60)
		assert.Zero(t, tipAvailable(t, hold), "ordered long ago, paid less than 72 hours ago")
		setTimes(now-100*60*60, now-72*60*60-1)
		assert.Equal(t, int64(10*wtUSD), tipAvailable(t, hold))
		setTimes(now-72*60*60+60, 0)
		assert.Zero(t, tipAvailable(t, hold), "old row without a payment time")
		setTimes(now-72*60*60-1, 0)
		assert.Equal(t, int64(10*wtUSD), tipAvailable(t, hold))
	})
}

func TestWalletTipRefusals(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, author := newTipAccount(t, 100*wtUSD, 100, 4), newTipAccount(t, 0, 0, 0)
		refuse := func(want error, order WalletTipOrder, limits WalletTipLimits) {
			t.Helper()
			before, rows := getUserQuotaFromDB(t, order.PayerId), len(tipTestRows(t))
			_, _, err := CreateWalletTip(order, limits)
			assert.ErrorIs(t, err, want)
			assert.Equal(t, before, getUserQuotaFromDB(t, order.PayerId))
			assert.Len(t, tipTestRows(t), rows)
		}
		give := func(order WalletTipOrder) {
			t.Helper()
			_, _, err := CreateWalletTip(order, tipTestLimits)
			require.NoError(t, err)
		}
		status := func(account tipAccount, value int) {
			t.Helper()
			require.NoError(t, DB.Model(&User{}).Where("id = ?", account.Id).Update("status", value).Error)
		}

		// Amounts: both ends of the range are allowed.
		refuse(ErrWalletTipAmount, tipOrderFor(payer, author, wtUSD/10-1, "small"), tipTestLimits)
		refuse(ErrWalletTipAmount, tipOrderFor(payer, author, 5*wtUSD+1, "large"), tipTestLimits)
		give(tipOrderFor(payer, author, wtUSD/10, "min"))
		give(tipOrderFor(payer, author, 5*wtUSD, "max"))

		// The voucher must name both accounts.
		stranger := newTipAccount(t, 0, 0, 0)
		wrongPayer := tipOrderFor(payer, author, wtUSD, "wrong-payer")
		wrongPayer.Voucher.Payer = stranger.PublicId
		refuse(ErrWalletTipVoucher, wrongPayer, tipTestLimits)
		wrongPayee := tipOrderFor(payer, author, wtUSD, "wrong-payee")
		wrongPayee.Voucher.Payee = stranger.PublicId
		refuse(ErrWalletTipPayeeUnavailable, wrongPayee, tipTestLimits)
		refuse(ErrWalletTipSelf, tipOrderFor(payer, payer, wtUSD, "self"), tipTestLimits)

		// Frozen, disabled, deleted, full.
		yes, no := true, false
		_, err := SetWalletTipFreeze(payer.Id, common.RoleRootUser, &yes, nil)
		require.NoError(t, err)
		refuse(ErrWalletTipFrozen, tipOrderFor(payer, author, wtUSD, "frozen"), tipTestLimits)
		_, err = SetWalletTipFreeze(payer.Id, common.RoleRootUser, &no, nil)
		require.NoError(t, err)
		_, err = SetWalletTipFreeze(author.Id, common.RoleRootUser, nil, &yes)
		require.NoError(t, err)
		refuse(ErrWalletTipPayeeUnavailable, tipOrderFor(payer, author, wtUSD, "frozen"), tipTestLimits)
		row, err := SetWalletTipFreeze(author.Id, common.RoleRootUser, nil, &no)
		require.NoError(t, err)
		assert.False(t, row.TipReceiveFrozen || row.TipSendFrozen)
		status(author, common.UserStatusDisabled)
		refuse(ErrWalletTipPayeeUnavailable, tipOrderFor(payer, author, wtUSD, "disabled"), tipTestLimits)
		status(author, common.UserStatusEnabled)
		status(payer, common.UserStatusDisabled)
		refuse(ErrWalletTipPayerUnavailable, tipOrderFor(payer, author, wtUSD, "disabled"), tipTestLimits)
		status(payer, common.UserStatusEnabled)
		full := newTipAccount(t, common.MaxWalletQuota-wtUSD+1, 0, 0)
		refuse(ErrWalletTipPayeeUnavailable, tipOrderFor(payer, full, wtUSD, "full"), tipTestLimits)
		require.NoError(t, DB.Delete(&User{}, stranger.Id).Error)
		refuse(ErrWalletTipPayeeUnavailable, tipOrderFor(payer, stranger, wtUSD, "deleted"), tipTestLimits)

		// Third tip to this author today is the last; another author is fine
		// until the day's $10 are reached.
		give(tipOrderFor(payer, author, wtUSD, "third"))
		refuse(ErrWalletTipPairLimit, tipOrderFor(payer, author, wtUSD, "fourth"), tipTestLimits)
		other := newTipAccount(t, 0, 0, 0)
		refuse(ErrWalletTipDailyLimit, tipOrderFor(payer, other, 4*wtUSD, "day"), tipTestLimits)
		give(tipOrderFor(payer, other, 10*wtUSD-61*wtUSD/10, "day"))
		refuse(ErrWalletTipDailyLimit, tipOrderFor(payer, other, wtUSD/10, "day2"), tipTestLimits)

		// The day ends at midnight UTC+8, the 30 days are rolling. Reversed tips
		// keep counting.
		yesterday := walletTransferDayStart(common.GetTimestamp()) - 1
		require.NoError(t, DB.Model(&MatchaWalletTip{}).Where("1 = 1").Update("created_at", yesterday).Error)
		give(tipOrderFor(payer, author, wtUSD, "today"))
		require.NoError(t, DB.Model(&MatchaWalletTip{}).Where("id = ?", tipTestRows(t)[0].Id).Update("quota", 45*wtUSD).Error)
		allowance, err := GetWalletTipAllowance(payer.Id, tipTestLimits)
		require.NoError(t, err)
		assert.Equal(t, int64(wtUSD), allowance.SentToday)
		assert.Greater(t, allowance.SentLast30Days, int64(50*wtUSD))
		limits := tipTestLimits
		limits.MonthlyQuota = allowance.SentLast30Days + wtUSD - 1
		require.NoError(t, IncreaseUserQuota(payer.Id, 100*wtUSD, true))
		wtPaidTopUp(t, payer.Id, PaymentProviderEpay, 100, 700, common.TopUpStatusSuccess)
		require.NoError(t, DB.Model(&TopUp{}).Where("user_id = ?", payer.Id).Update("create_time", 1).Error)
		refuse(ErrWalletTipMonthlyLimit, tipOrderFor(payer, author, wtUSD, "month"), limits)
		monthAgo := common.GetTimestamp() - 30*24*60*60 - 1
		require.NoError(t, DB.Model(&MatchaWalletTip{}).Where("created_at = ?", yesterday).Update("created_at", monthAgo).Error)
		_, _, err = CreateWalletTip(tipOrderFor(payer, author, wtUSD, "month"), limits)
		assert.NoError(t, err)
	})
}

func TestWalletTipModeAndOrderChecks(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, author := newTipAccount(t, 10*wtUSD, 10, 4), newTipAccount(t, 0, 0, 0)
		order := tipOrderFor(payer, author, wtUSD, "mode")
		resolve := func(change func(*WalletTipVoucher)) error {
			voucher := order.Voucher
			change(&voucher)
			resolved, err := ResolveWalletTipOrder(payer.Id, wtUSD, order.IdempotencyKey, voucher)
			if err == nil {
				assert.Equal(t, order, resolved)
			}
			return err
		}
		assert.NoError(t, resolve(func(*WalletTipVoucher) {}))
		assert.ErrorIs(t, resolve(func(v *WalletTipVoucher) { v.Payer = author.PublicId }), ErrWalletTipVoucher)
		assert.ErrorIs(t, resolve(func(v *WalletTipVoucher) { v.Payee = payer.PublicId }), ErrWalletTipSelf)
		assert.ErrorIs(t, resolve(func(v *WalletTipVoucher) { v.Payee = "au_aaaaaaaaaaaaaaaa" }), ErrWalletTipPayeeUnavailable)
		noNumber := createReserveTestUser(t, 10*wtUSD)
		_, err := ResolveWalletTipOrder(noNumber.Id, wtUSD, order.IdempotencyKey, order.Voucher)
		assert.ErrorIs(t, err, ErrWalletTipVoucher)

		for name, set := range map[string]func(on bool){
			"batch update": func(on bool) { common.BatchUpdateEnabled = on },
			"redis":        func(on bool) { common.RedisEnabled = on },
		} {
			set(true)
			_, _, err := CreateWalletTip(order, tipTestLimits)
			_, allowanceErr := GetWalletTipAllowance(payer.Id, tipTestLimits)
			_, reverseErr := ReverseWalletTip("tip_aaaaaaaaaaaaaaaaaaaa", 1, common.RoleRootUser, "x")
			set(false)
			assert.ErrorIs(t, err, ErrWalletTipUnavailable, name)
			assert.ErrorIs(t, allowanceErr, ErrWalletTipUnavailable, name)
			assert.ErrorIs(t, reverseErr, ErrWalletTipUnavailable, name)
		}
		assert.Empty(t, tipTestRows(t))
	})
}

func TestWalletTipReversal(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, author := newTipAccount(t, 20*wtUSD, 20, 4), newTipAccount(t, 0, 0, 0)
		give := func(quota int, key string) *MatchaWalletTip {
			t.Helper()
			limits := looseTipLimits
			tip, _, err := CreateWalletTip(tipOrderFor(payer, author, quota, key), limits)
			require.NoError(t, err)
			return tip
		}
		full, part, none := give(2*wtUSD, "full"), give(3*wtUSD, "part"), give(wtUSD, "none")

		// Both accounts must rank below the operator.
		require.NoError(t, DB.Model(&User{}).Where("id = ?", author.Id).Update("role", common.RoleAdminUser).Error)
		_, err := ReverseWalletTip(full.TipId, 1, common.RoleAdminUser, "x")
		assert.ErrorIs(t, err, ErrWalletTipOperatorForbidden)
		require.NoError(t, DB.Model(&User{}).Where("id = ?", author.Id).Update("role", common.RoleCommonUser).Error)
		require.NoError(t, DB.Model(&User{}).Where("id = ?", payer.Id).Update("role", common.RoleAdminUser).Error)
		_, err = ReverseWalletTip(full.TipId, 1, common.RoleAdminUser, "x")
		assert.ErrorIs(t, err, ErrWalletTipOperatorForbidden)
		require.NoError(t, DB.Model(&User{}).Where("id = ?", payer.Id).Update("role", common.RoleCommonUser).Error)
		_, err = ReverseWalletTip("tip_aaaaaaaaaaaaaaaaaaaa", 1, common.RoleRootUser, "x")
		assert.ErrorIs(t, err, ErrWalletTipNotFound)

		// 20 administrators at once: one reversal.
		var ok, already atomic.Int64
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				_, err := ReverseWalletTip(full.TipId, 9, common.RoleAdminUser, "重复点击")
				switch {
				case err == nil:
					ok.Add(1)
				case errors.Is(err, ErrWalletTipAlreadyReversed):
					already.Add(1)
				default:
					t.Errorf("unexpected error: %v", err)
				}
			})
		}
		wg.Wait()
		assert.Equal(t, []int64{1, 19}, []int64{ok.Load(), already.Load()})
		assert.Equal(t, 16*wtUSD, getUserQuotaFromDB(t, payer.Id))
		assert.Equal(t, 4*wtUSD, getUserQuotaFromDB(t, author.Id))
		row := tipTestRows(t)[0]
		assert.Equal(t, []any{WalletTipStatusReversed, 2 * wtUSD, 9, "重复点击"}, []any{row.Status, row.ReversedQuota, row.ReversedBy, row.ReverseReason})
		assert.Equal(t, 2*wtUSD, row.Quota, "the amount of the tip stays")
		assert.NotZero(t, row.ReversedAt)

		// The author spent most of it: only the rest comes back, to a deleted
		// author too. Never more than the balance, never below zero.
		require.NoError(t, DB.Model(&User{}).Where("id = ?", author.Id).Update("quota", wtUSD).Error)
		require.NoError(t, DB.Delete(&User{}, author.Id).Error)
		reversed, err := ReverseWalletTip(part.TipId, 9, common.RoleAdminUser, "部分")
		require.NoError(t, err)
		assert.Equal(t, wtUSD, reversed.ReversedQuota)
		assert.Equal(t, 17*wtUSD, getUserQuotaFromDB(t, payer.Id))
		var gone User
		require.NoError(t, DB.Unscoped().First(&gone, author.Id).Error)
		assert.Zero(t, gone.Quota)
		_, err = ReverseWalletTip(none.TipId, 9, common.RoleAdminUser, "没钱了")
		assert.ErrorIs(t, err, ErrWalletTipNothingToReverse)
		require.NoError(t, DB.Unscoped().Model(&User{}).Where("id = ?", author.Id).Update("quota", -5).Error)
		_, err = ReverseWalletTip(none.TipId, 9, common.RoleAdminUser, "负数")
		assert.ErrorIs(t, err, ErrWalletTipNothingToReverse)

		// Tipping again: $2 and $1 came back, $1+$2 are gone.
		assert.Equal(t, int64(17*wtUSD), tipAvailable(t, payer))

		// A deleted payer gets nothing.
		require.NoError(t, DB.Unscoped().Model(&User{}).Where("id = ?", author.Id).Update("quota", wtUSD).Error)
		require.NoError(t, DB.Delete(&User{}, payer.Id).Error)
		_, err = ReverseWalletTip(none.TipId, 9, common.RoleAdminUser, "付款方已删")
		assert.ErrorIs(t, err, ErrWalletTipPayerUnavailable)
	})
}

func TestWalletTipListPagesAndHidesThePayer(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		author := newTipAccount(t, 0, 0, 0)
		var want []string
		for i := range 5 {
			payer := newTipAccount(t, wtUSD, 1, 4)
			tip, _, err := CreateWalletTip(tipOrderFor(payer, author, wtUSD/2, fmt.Sprint("l", i)), tipTestLimits)
			require.NoError(t, err)
			// Three in the same second.
			at := int64(1_700_000_000 + max(0, i-2))
			require.NoError(t, DB.Model(&MatchaWalletTip{}).Where("tip_id = ?", tip.TipId).Update("created_at", at).Error)
			want = append(want, fmt.Sprint(at, tip.TipId))
			sent, next, err := ListWalletTips(payer.Id, false, "", 20)
			require.NoError(t, err)
			require.Len(t, sent, 1)
			assert.Empty(t, next)
			assert.Equal(t, "抹茶画师", sent[0].AuthorName)
		}
		var got []string
		cursor := ""
		for page := 0; page == 0 || cursor != ""; page++ {
			require.Less(t, page, 5)
			tips, next, err := ListWalletTips(author.Id, true, cursor, 2)
			require.NoError(t, err)
			for _, tip := range tips {
				got = append(got, fmt.Sprint(tip.CreatedAt, tip.TipId))
				assert.Zero(t, tip.PayerId)
				assert.Empty(t, tip.IdempotencyKey+tip.VoucherJti+tip.AuthorName)
				assert.Zero(t, tip.PayerBalanceBefore)
			}
			cursor = next
		}
		assert.ElementsMatch(t, want, got)
		assert.IsDecreasing(t, got)
		for _, bad := range []string{"x", "1.tip_", "1' OR 1=1", "99999999999999.tip_aaaaaaaaaaaaaaaaaaaa"} {
			_, _, err := ListWalletTips(author.Id, true, bad, 2)
			assert.ErrorIs(t, err, ErrWalletTipInvalid, bad)
		}
	})
}

func TestWalletTipSummary(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		a, b := newTipAccount(t, 20*wtUSD, 20, 4), newTipAccount(t, 20*wtUSD, 20, 4)
		author := newTipAccount(t, 0, 0, 0)
		var tips []*MatchaWalletTip
		for i, payer := range []tipAccount{a, a, b} {
			tip, _, err := CreateWalletTip(tipOrderFor(payer, author, 2*wtUSD, fmt.Sprint("s", i)), tipTestLimits)
			require.NoError(t, err)
			tips = append(tips, tip)
		}
		_, err := ReverseWalletTip(tips[0].TipId, 1, common.RoleRootUser, "x")
		require.NoError(t, err)
		// The figures leave out the last minute, whose log lines may be on the way.
		require.NoError(t, DB.Model(&MatchaWalletTip{}).Where("1 = 1").Update("created_at", common.GetTimestamp()-61).Error)
		summarize := func(limits WalletTipLimits) *WalletTipSummary {
			t.Helper()
			summary, err := SummarizeWalletTips(limits)
			require.NoError(t, err)
			return summary
		}
		summary := summarize(tipTestLimits)
		assert.Equal(t, []int64{3, 6 * wtUSD, 1, 2 * wtUSD}, []int64{summary.Tips, summary.Quota, summary.Reversed, summary.ReversedQuota})
		assert.True(t, summary.OK, "%+v", summary)
		assert.Equal(t, []WalletTipPayeeSummary{{UserId: author.Id, PublicId: author.PublicId, Payers: 2, Tips: 3, Quota: 6 * wtUSD}}, summary.TopPayees)

		// Each figure notices its own kind of trouble.
		require.NoError(t, LOG_DB.Where("request_id = ? AND user_id = ?", tips[1].TipId, author.Id).Delete(&Log{}).Error)
		summary = summarize(tipTestLimits)
		assert.Equal(t, int64(1), summary.LogDifference)
		assert.False(t, summary.OK)
		require.NoError(t, DB.Model(&MatchaWalletTip{}).Where("tip_id = ?", tips[2].TipId).Update("payer_id", author.Id).Error)
		assert.Equal(t, int64(1), summarize(tipTestLimits).SelfTips)
		if common.GetTimestamp()-61 >= walletTransferDayStart(common.GetTimestamp()) {
			limits := tipTestLimits
			limits.DailyQuota = 4*wtUSD - 1
			assert.Equal(t, int64(1), summarize(limits).OverLimit)
			limits.PayeeDailyQuota = 6*wtUSD - 1
			assert.Equal(t, int64(2), summarize(limits).OverLimit)
		}
		limits := tipTestLimits
		limits.MonthlyQuota = 4*wtUSD - 1
		assert.Equal(t, int64(1), summarize(limits).OverLimit)
	})
}

func TestWalletTipFreezeNeedsRank(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		yes := true
		user, admin := createReserveTestUser(t, 0), createReserveTestUser(t, 0)
		require.NoError(t, DB.Model(&User{}).Where("id = ?", admin.Id).Update("role", common.RoleAdminUser).Error)
		row, err := SetWalletTipFreeze(user.Id, common.RoleAdminUser, &yes, &yes)
		require.NoError(t, err, "an account without a number gets one")
		assert.True(t, row.TipSendFrozen && row.TipReceiveFrozen)
		_, err = SetWalletTipFreeze(admin.Id, common.RoleAdminUser, &yes, nil)
		assert.ErrorIs(t, err, ErrWalletTipOperatorForbidden)
		_, err = SetWalletTipFreeze(99999999, common.RoleRootUser, &yes, nil)
		assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
	})
}

// A received tip cannot leave through the transfer to the picture service.
func TestWalletTransferAfterTips(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		_, priv, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		setWalletTransferSigningKey(priv)
		t.Cleanup(func() { setWalletTransferSigningKey(nil) })
		transferable := func(account tipAccount) int64 {
			t.Helper()
			allowance, err := GetWalletTransferAllowance(account.Id, wtLimits)
			require.NoError(t, err)
			return allowance.Available
		}

		// The author paid $5 and spent all of it; the free $4 on top is what
		// the old rule would let out.
		author := newTipAccount(t, 5*wtUSD, 5, 4)
		require.NoError(t, IncreaseUserQuota(author.Id, 4*wtUSD, true))
		require.NoError(t, decreaseUserQuota(author.Id, 5*wtUSD))
		UpdateUserUsedQuota(author.Id, 5*wtUSD)
		assert.Equal(t, int64(4*wtUSD), transferable(author), "without tips the rule is the old one")

		payer := newTipAccount(t, 10*wtUSD, 10, 4)
		_, _, err = CreateWalletTip(tipOrderFor(payer, author, 3*wtUSD, "out"), tipTestLimits)
		require.NoError(t, err)
		assert.Equal(t, 7*wtUSD, getUserQuotaFromDB(t, author.Id))
		assert.Zero(t, transferable(author))
		_, _, err = CreateWalletTransferOut(author.Id, 1, "matcha-camera", wtKey("out"), wtLimits)
		assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid)

		// The payer's tips count against what they may transfer.
		assert.Equal(t, int64(7*wtUSD), transferable(payer))
		require.NoError(t, IncreaseUserQuota(payer.Id, 50*wtUSD, true))
		_, _, err = CreateWalletTransferOut(payer.Id, 7*wtUSD+1, "matcha-camera", wtKey("p1"), wtLimits)
		assert.ErrorIs(t, err, ErrWalletTransferExceedsPaid)
		_, _, err = CreateWalletTransferOut(payer.Id, 7*wtUSD, "matcha-camera", wtKey("p2"), wtLimits)
		require.NoError(t, err)
		assert.Zero(t, tipAvailable(t, payer), "and the other way round")

		// Taken back in full, a tip leaves no trace in the rule; in part, it does.
		second := newTipAccount(t, 4*wtUSD, 4, 4)
		require.NoError(t, IncreaseUserQuota(second.Id, 4*wtUSD, true))
		UpdateUserUsedQuota(second.Id, 4*wtUSD)
		giver := newTipAccount(t, 10*wtUSD, 10, 4)
		assert.Equal(t, int64(4*wtUSD), transferable(second))
		tip, _, err := CreateWalletTip(tipOrderFor(giver, second, wtUSD, "small"), tipTestLimits)
		require.NoError(t, err)
		assert.Zero(t, transferable(second))
		_, err = ReverseWalletTip(tip.TipId, 1, common.RoleRootUser, "全额")
		require.NoError(t, err)
		assert.Equal(t, int64(4*wtUSD), transferable(second))
		tip, _, err = CreateWalletTip(tipOrderFor(giver, second, wtUSD, "small2"), tipTestLimits)
		require.NoError(t, err)
		require.NoError(t, DB.Model(&User{}).Where("id = ?", second.Id).Update("quota", wtUSD/2).Error)
		_, err = ReverseWalletTip(tip.TipId, 1, common.RoleRootUser, "部分")
		require.NoError(t, err)
		require.NoError(t, IncreaseUserQuota(second.Id, 4*wtUSD, true))
		assert.Zero(t, transferable(second))

		// New paid money is transferable again, received tips are not.
		wtPaidTopUp(t, author.Id, PaymentProviderEpay, 2, 14, common.TopUpStatusSuccess)
		require.NoError(t, IncreaseUserQuota(author.Id, 2*wtUSD, true))
		assert.Equal(t, int64(2*wtUSD), transferable(author))
	})
}

// referenceWalletTransferAvailable is the rule before tips existed, kept as
// it was in origin/main 43dd7dff3.
func referenceWalletTransferAvailable(t *testing.T, userId, balance, dailyLimitQuota int, now int64) (available int64, check func(quota int) error) {
	t.Helper()
	paid, err := walletTransferPaidQuotaTx(DB, userId)
	require.NoError(t, err)
	paidQuota := min(paid.IntPart(), int64(common.MaxWalletQuota)*1000)
	transferred, err := walletTransferSumTx(DB, userId, 0)
	require.NoError(t, err)
	today, err := walletTransferSumTx(DB, userId, walletTransferDayStart(now))
	require.NoError(t, err)
	available = max(0, min(int64(balance), paidQuota-transferred, int64(dailyLimitQuota)-today))
	return available, func(quota int) error {
		switch {
		case quota > balance:
			return ErrWalletTransferInsufficient
		case int64(quota) > paidQuota-transferred:
			return ErrWalletTransferExceedsPaid
		case int64(quota) > int64(dailyLimitQuota)-today:
			return ErrWalletTransferDailyLimit
		}
		return nil
	}
}

// Accounts without tips get exactly the old answers, whatever else they did,
// also when other accounts tip.
func TestWalletTransferWithoutTipsIsUnchanged(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		random := rand.New(rand.NewPCG(1222, 1719))
		a, b := newTipAccount(t, 5*wtUSD, 5, 4), newTipAccount(t, 0, 0, 0)
		_, _, err := CreateWalletTip(tipOrderFor(a, b, wtUSD, "other"), tipTestLimits)
		require.NoError(t, err)

		providers := []string{PaymentProviderEpay, PaymentProviderStripe, PaymentProviderCreem, PaymentProviderBalance, PaymentProviderWaffo, ""}
		statuses := []string{common.TopUpStatusSuccess, common.TopUpStatusSuccess, common.TopUpStatusPending, common.TopUpStatusExpired}
		now := common.GetTimestamp()
		var users []User
		var topUps []TopUp
		var transfers []MatchaWalletTransfer
		var orders []SubscriptionOrder
		for i := range 150 {
			id := 100_000 + i
			users = append(users, User{Id: id, Username: fmt.Sprint("rnd", id), AffCode: fmt.Sprint("rnd", id), Status: common.UserStatusEnabled,
				Quota: random.IntN(60*wtUSD) - 2*wtUSD, UsedQuota: random.IntN(40*wtUSD) - wtUSD})
			for range random.IntN(5) {
				topUps = append(topUps, TopUp{UserId: id, Amount: int64(random.IntN(20)), Money: float64(random.IntN(14000)) / 100,
					TradeNo: "R" + common.GetRandomString(16), PaymentProvider: providers[random.IntN(len(providers))],
					Status: statuses[random.IntN(len(statuses))], CreateTime: now - random.Int64N(10*24*3600)})
			}
			for j := range random.IntN(4) {
				transfers = append(transfers, MatchaWalletTransfer{TransferId: "wt_" + common.GetRandomString(16), UserId: id, IdempotencyKey: wtKey(fmt.Sprint(j)),
					Destination: "matcha-camera", Quota: random.IntN(8 * wtUSD), Status: WalletTransferStatusSuccess, CreatedAt: now - random.Int64N(3*24*3600)})
			}
			if random.IntN(3) == 0 {
				orders = append(orders, SubscriptionOrder{UserId: id, Money: 1, TradeNo: "S" + common.GetRandomString(16), PaymentProvider: PaymentProviderBalance,
					Status: common.TopUpStatusSuccess, ProviderPayload: "charged_quota=500000"})
			}
		}
		require.NoError(t, DB.CreateInBatches(&users, 50).Error)
		require.NoError(t, DB.CreateInBatches(&topUps, 50).Error)
		require.NoError(t, DB.CreateInBatches(&transfers, 50).Error)
		require.NoError(t, DB.CreateInBatches(&orders, 50).Error)

		answers := map[string]int{}
		for _, user := range users {
			limit := random.IntN(30) * wtUSD
			want, check := referenceWalletTransferAvailable(t, user.Id, user.Quota, limit, now)
			got, err := walletTransferAllowanceTx(DB, user.Id, user.Quota, limit, now)
			require.NoError(t, err)
			assert.Zero(t, got.TipDeduction)
			require.Equal(t, want, got.Available, "account %+v", user)
			for _, quota := range []int{1, int(want), int(want) + 1, random.IntN(60 * wtUSD)} {
				wantErr := check(quota)
				require.Equal(t, wantErr, walletTransferCheck(quota, user.Quota, got, WalletTransferLimits{DailyLimitQuota: limit}))
				answers[fmt.Sprint(wantErr)]++
			}
		}
		assert.Len(t, answers, 4, "the data reaches every outcome: %v", answers)
	})
}

func TestWalletTipMigrationKeepsRows(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, author := newTipAccount(t, 10*wtUSD, 10, 4), newTipAccount(t, 0, 0, 0)
		_, _, err := CreateWalletTip(tipOrderFor(payer, author, wtUSD, "m"), tipTestLimits)
		require.NoError(t, err)
		before := tipTestRows(t)
		require.NoError(t, DB.AutoMigrate(&MatchaPublicId{}, &MatchaWalletTip{}))
		assert.Equal(t, before, tipTestRows(t))
		// The database itself refuses a second row for a key or a voucher.
		for name, change := range map[string]func(*MatchaWalletTip){
			"key":     func(tip *MatchaWalletTip) { tip.VoucherJti = newTipTestJti() },
			"voucher": func(tip *MatchaWalletTip) { tip.IdempotencyKey = wtKey("other") },
			"tip id": func(tip *MatchaWalletTip) {
				tip.IdempotencyKey, tip.VoucherJti = wtKey("other"), newTipTestJti()
			},
		} {
			row := before[0]
			row.Id = 0
			if name != "tip id" {
				row.TipId, err = newWalletTipId()
				require.NoError(t, err)
			}
			change(&row)
			assert.Error(t, DB.Create(&row).Error, name)
		}
		assert.Len(t, tipTestRows(t), 1)
	})
}

// Text in every script a pet name may use survives the round trip.
func TestWalletTipNamesRoundTrip(t *testing.T) {
	forEachTipTestDB(t, func(t *testing.T) {
		payer, author := newTipAccount(t, 10*wtUSD, 10, 4), newTipAccount(t, 0, 0, 0)
		order := tipOrderFor(payer, author, wtUSD, "n")
		order.Voucher.PetName = strings.Repeat("🐾", 32) + strings.Repeat("茶", 32)
		order.Voucher.AuthorName = "O'Neil \"; DROP TABLE users; --"
		require.True(t, validWalletTipName(order.Voucher.PetName) && validWalletTipName(order.Voucher.AuthorName))
		_, _, err := CreateWalletTip(order, tipTestLimits)
		require.NoError(t, err)
		row := tipTestRows(t)[0]
		assert.Equal(t, order.Voucher.PetName, row.PetName)
		assert.Equal(t, order.Voucher.AuthorName, row.AuthorName)
	})
}
