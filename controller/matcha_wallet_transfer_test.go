package controller

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Fork tests for the wallet transfer-out endpoints, through the real handlers.

const wtCtlUSD = 500000

func setWalletTransferOptionsForTest(t *testing.T, values map[string]string) {
	t.Helper()
	require.NoError(t, config.UpdateConfigFromMap(config.GlobalConfig.Get("matcha_wallet_transfer"), values))
}

// setupWalletTransferControllerTest leaves the feature at its defaults (off,
// no key) and returns the database.
func setupWalletTransferControllerTest(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TopUp{}, &model.Log{}, &model.MatchaWalletTransfer{}, &model.MatchaWalletTip{}))
	oldQuotaPerUnit := common.QuotaPerUnit
	oldPrice := operation_setting.Price
	old := operation_setting.GetMatchaWalletTransferSetting()
	t.Cleanup(func() {
		common.QuotaPerUnit = oldQuotaPerUnit
		operation_setting.Price = oldPrice
		setWalletTransferOptionsForTest(t, map[string]string{
			"enabled": strconv.FormatBool(old.Enabled), "daily_limit": strconv.Itoa(old.DailyLimit), "destinations": old.Destinations,
		})
		model.SetWalletTransferSigningKey(nil)
	})
	common.QuotaPerUnit = wtCtlUSD
	// Top-ups below are paid at ¥7 per $1 (the paid-money basis).
	operation_setting.Price = 7
	model.SetWalletTransferSigningKey(nil)
	return db
}

func enableWalletTransfer(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	model.SetWalletTransferSigningKey(priv)
	setWalletTransferOptionsForTest(t, map[string]string{"enabled": "true", "daily_limit": "50", "destinations": "matcha-camera"})
	return pub
}

func wtCtlUser(t *testing.T, db *gorm.DB, id int, balance int, paidUSD int64) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{Id: id, Username: "wt" + strconv.Itoa(id), AffCode: "wtaff" + strconv.Itoa(id),
		Status: common.UserStatusEnabled, Quota: balance}).Error)
	if paidUSD > 0 {
		require.NoError(t, db.Create(&model.TopUp{UserId: id, Amount: paidUSD, Money: float64(paidUSD) * 7, TradeNo: "USR" + strconv.Itoa(id),
			PaymentMethod: "alipay", PaymentProvider: model.PaymentProviderEpay, Status: common.TopUpStatusSuccess}).Error)
	}
}

type wtResp struct {
	Success bool           `json:"success"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data"`
}

func wtCall(t *testing.T, method string, userId int, body string, key string) (wtResp, string) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	if method == http.MethodPost {
		c.Request = httptest.NewRequest(http.MethodPost, "/api/user/self/wallet/transfer-out", strings.NewReader(body))
		c.Set("id", userId)
		WalletTransferOut(c)
	} else {
		c.Request = httptest.NewRequest(http.MethodGet, "/api/user/self/wallet/transfers/"+url.PathEscape(key), nil)
		c.Params = gin.Params{{Key: "idempotency_key", Value: key}}
		c.Set("id", userId)
		GetWalletTransfer(c)
	}
	require.Equal(t, http.StatusOK, w.Code)
	var r wtResp
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &r), w.Body.String())
	return r, w.Body.String()
}

func wtBody(quota int, key string) string {
	return `{"quota":` + strconv.Itoa(quota) + `,"destination":"matcha-camera","idempotency_key":"` + key + `"}`
}

func wtQuota(t *testing.T, db *gorm.DB, id int) int {
	t.Helper()
	var u model.User
	require.NoError(t, db.Select("quota").First(&u, id).Error)
	return u.Quota
}

func wtCount(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Table(table).Count(&n).Error)
	return n
}

const wtCtlKey = "camera-0123456789abcdef"

// Switched off (the default), the endpoints answer "disabled" before looking
// at the request and write nothing anywhere.
func TestWalletTransferOffHasNoSideEffects(t *testing.T) {
	db := setupWalletTransferControllerTest(t)
	wtCtlUser(t, db, 1, 10*wtCtlUSD, 10)
	before := map[string]int64{"users": wtCount(t, db, "users"), "logs": wtCount(t, db, "logs"), "top_ups": wtCount(t, db, "top_ups")}

	check := func(label string) {
		t.Helper()
		for _, body := range []string{wtBody(wtCtlUSD, wtCtlKey), "not json", `{"quota":-1}`, ""} {
			r, raw := wtCall(t, http.MethodPost, 1, body, "")
			assert.Equal(t, "wallet_transfer_disabled", r.Code, label+": "+raw)
			assert.False(t, r.Success)
			assert.Nil(t, r.Data)
		}
		for _, key := range []string{wtCtlKey, "bad key"} {
			r, raw := wtCall(t, http.MethodGet, 1, "", key)
			assert.Equal(t, "wallet_transfer_disabled", r.Code, label+": "+raw)
		}
		assert.Equal(t, 10*wtCtlUSD, wtQuota(t, db, 1), label)
		assert.Equal(t, int64(0), wtCount(t, db, "matcha_wallet_transfers"), label)
		for table, n := range before {
			assert.Equal(t, n, wtCount(t, db, table), label+" "+table)
		}
	}
	check("defaults")

	// Option on but no signing key: still off.
	setWalletTransferOptionsForTest(t, map[string]string{"enabled": "true"})
	check("no key")

	// Key loaded but option off: still off.
	setWalletTransferOptionsForTest(t, map[string]string{"enabled": "false"})
	_, priv, _ := ed25519.GenerateKey(nil)
	model.SetWalletTransferSigningKey(priv)
	check("option off")

	// Invalid options count as off.
	for _, bad := range []map[string]string{
		{"enabled": "true", "daily_limit": "0"},
		{"enabled": "true", "daily_limit": "1001"},
		{"enabled": "true", "daily_limit": "50", "destinations": "somewhere-else"},
		{"enabled": "true", "daily_limit": "50", "destinations": ""},
	} {
		setWalletTransferOptionsForTest(t, bad)
		check("invalid options")
	}
}

func TestWalletTransferEndpointsHappyPathReplayAndQuery(t *testing.T) {
	db := setupWalletTransferControllerTest(t)
	pub := enableWalletTransfer(t)
	wtCtlUser(t, db, 2, 10*wtCtlUSD, 10)

	r, raw := wtCall(t, http.MethodPost, 2, wtBody(3*wtCtlUSD, wtCtlKey), "")
	require.True(t, r.Success, raw)
	assert.Equal(t, false, r.Data["replayed"])
	assert.EqualValues(t, 3*wtCtlUSD, r.Data["quota"])
	assert.EqualValues(t, wtCtlUSD, r.Data["quota_per_unit"])
	receipt, sig := r.Data["receipt"].(string), r.Data["signature"].(string)
	assert.True(t, model.VerifyWalletTransferReceipt(pub, receipt, sig))
	var rec model.WalletTransferReceipt
	require.NoError(t, json.Unmarshal([]byte(receipt), &rec))
	assert.Equal(t, 2, rec.UserId)
	assert.Equal(t, r.Data["transfer_id"], rec.TransferId)
	assert.Equal(t, 7*wtCtlUSD, wtQuota(t, db, 2))

	// Retry with the same key: same receipt, no second debit.
	r2, raw := wtCall(t, http.MethodPost, 2, wtBody(3*wtCtlUSD, wtCtlKey), "")
	require.True(t, r2.Success, raw)
	assert.Equal(t, true, r2.Data["replayed"])
	assert.Equal(t, receipt, r2.Data["receipt"])
	assert.Equal(t, sig, r2.Data["signature"])
	assert.Equal(t, 7*wtCtlUSD, wtQuota(t, db, 2))

	// Query by key returns the same receipt; another user cannot see it.
	q, raw := wtCall(t, http.MethodGet, 2, "", wtCtlKey)
	require.True(t, q.Success, raw)
	assert.Equal(t, receipt, q.Data["receipt"])
	wtCtlUser(t, db, 3, 0, 0)
	q3, _ := wtCall(t, http.MethodGet, 3, "", wtCtlKey)
	assert.Equal(t, "wallet_transfer_not_found", q3.Code)
	nf, _ := wtCall(t, http.MethodGet, 2, "", "camera-ffffffffffffffff")
	assert.Equal(t, "wallet_transfer_not_found", nf.Code)

	// Switched off afterwards: no new transfers, but the existing one stays
	// readable so a caller that timed out can still settle it.
	setWalletTransferOptionsForTest(t, map[string]string{"enabled": "false"})
	off, _ := wtCall(t, http.MethodPost, 2, wtBody(wtCtlUSD, "camera-1111111111111111"), "")
	assert.Equal(t, "wallet_transfer_disabled", off.Code)
	q, raw = wtCall(t, http.MethodGet, 2, "", wtCtlKey)
	require.True(t, q.Success, raw)
	assert.Equal(t, receipt, q.Data["receipt"])
	nf, _ = wtCall(t, http.MethodGet, 2, "", "camera-ffffffffffffffff")
	assert.Equal(t, "wallet_transfer_disabled", nf.Code)
	assert.Equal(t, 7*wtCtlUSD, wtQuota(t, db, 2))
}

func TestWalletTransferEndpointRefusals(t *testing.T) {
	db := setupWalletTransferControllerTest(t)
	enableWalletTransfer(t)
	setWalletTransferOptionsForTest(t, map[string]string{"daily_limit": "5"})
	wtCtlUser(t, db, 4, 20*wtCtlUSD, 3) // $20 balance, $3 paid

	for _, body := range []string{
		"not json",
		`{"quota":1.5,"destination":"matcha-camera","idempotency_key":"` + wtCtlKey + `"}`,
		`{"quota":"100","destination":"matcha-camera","idempotency_key":"` + wtCtlKey + `"}`,
		`{"quota":0,"destination":"matcha-camera","idempotency_key":"` + wtCtlKey + `"}`,
		`{"quota":100,"destination":"matcha-camera","idempotency_key":"short"}`,
		`{"quota":100,"destination":"matcha-camera","idempotency_key":"` + wtCtlKey + `","extra":1}`,
		`{"quota":100,"destination":"matcha-camera","idempotency_key":"` + wtCtlKey + `"}{"quota":5}`,
		`{"quota":100,"destination":"matcha-camera","idempotency_key":"` + wtCtlKey + `","pad":"` + strings.Repeat("x", 5000) + `"}`,
	} {
		r, raw := wtCall(t, http.MethodPost, 4, body, "")
		assert.Equal(t, "wallet_transfer_invalid_request", r.Code, raw)
	}
	r, _ := wtCall(t, http.MethodPost, 4, `{"quota":100,"destination":"elsewhere","idempotency_key":"`+wtCtlKey+`"}`, "")
	assert.Equal(t, "wallet_transfer_destination_not_allowed", r.Code)

	r, raw := wtCall(t, http.MethodPost, 4, wtBody(3*wtCtlUSD+1, "camera-aaaaaaaaaaaaaaaa"), "")
	assert.Equal(t, "wallet_transfer_exceeds_paid", r.Code, raw)
	assert.EqualValues(t, 3*wtCtlUSD, r.Data["available_quota"])

	r, raw = wtCall(t, http.MethodPost, 4, wtBody(2*wtCtlUSD, "camera-bbbbbbbbbbbbbbbb"), "")
	require.True(t, r.Success, raw)
	r, _ = wtCall(t, http.MethodPost, 4, wtBody(3*wtCtlUSD, "camera-bbbbbbbbbbbbbbbb"), "")
	assert.Equal(t, "wallet_transfer_idempotency_conflict", r.Code)

	// Lower the daily limit below what is left of the paid total.
	setWalletTransferOptionsForTest(t, map[string]string{"daily_limit": "2"})
	r, _ = wtCall(t, http.MethodPost, 4, wtBody(1, "camera-cccccccccccccccc"), "")
	assert.Equal(t, "wallet_transfer_daily_limit", r.Code)
	assert.EqualValues(t, 0, r.Data["available_quota"])

	setWalletTransferOptionsForTest(t, map[string]string{"daily_limit": "50"})
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 4).Update("quota", 0).Error)
	r, _ = wtCall(t, http.MethodPost, 4, wtBody(1, "camera-dddddddddddddddd"), "")
	assert.Equal(t, "wallet_transfer_insufficient_balance", r.Code)

	q, _ := wtCall(t, http.MethodGet, 4, "", "bad key!")
	assert.Equal(t, "wallet_transfer_invalid_request", q.Code)
	assert.Equal(t, int64(1), wtCount(t, db, "matcha_wallet_transfers"))
}

// S-1 (review and recheck 2026-12-05): with Redis the feature is off whatever
// the option says. Both endpoints answer "disabled" before looking at the
// request; nothing is written and the cache is not touched, cold or warm. A
// transfer made before Redis was switched on is not readable either.
func TestWalletTransferOffWithRedis(t *testing.T) {
	db := setupWalletTransferControllerTest(t)
	enableWalletTransfer(t)
	wtCtlUser(t, db, 5, 10*wtCtlUSD, 10)
	r, raw := wtCall(t, http.MethodPost, 5, wtBody(wtCtlUSD, wtCtlKey), "")
	require.True(t, r.Success, raw)
	wtCtlUser(t, db, 6, 10*wtCtlUSD, 10)

	server := miniredis.RunT(t)
	oldEnabled, oldRDB := common.RedisEnabled, common.RDB
	common.RedisEnabled = true
	common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() {
		_ = common.RDB.Close()
		common.RedisEnabled, common.RDB = oldEnabled, oldRDB
	})

	for _, warm := range []bool{false, true} {
		if warm {
			for _, id := range []int{5, 6} {
				_, err := model.GetUserCache(id)
				require.NoError(t, err)
			}
		}
		cacheBefore, commands := server.Dump(), server.CommandCount()
		for _, id := range []int{5, 6} {
			for _, body := range []string{wtBody(wtCtlUSD, "camera-2222222222222222"), wtBody(wtCtlUSD, wtCtlKey), "not json"} {
				r, raw := wtCall(t, http.MethodPost, id, body, "")
				assert.Equal(t, "wallet_transfer_disabled", r.Code, raw)
				assert.False(t, r.Success)
				assert.Nil(t, r.Data)
			}
			for _, key := range []string{wtCtlKey, "camera-2222222222222222", "bad key"} {
				r, raw := wtCall(t, http.MethodGet, id, "", key)
				assert.Equal(t, "wallet_transfer_disabled", r.Code, raw)
				assert.Nil(t, r.Data)
			}
		}
		assert.Equal(t, commands, server.CommandCount(), "warm=%v: no cache access", warm)
		assert.Equal(t, cacheBefore, server.Dump(), "warm=%v: cache unchanged", warm)
		assert.Equal(t, 9*wtCtlUSD, wtQuota(t, db, 5), "warm=%v", warm)
		assert.Equal(t, 10*wtCtlUSD, wtQuota(t, db, 6), "warm=%v", warm)
		assert.Equal(t, int64(1), wtCount(t, db, "matcha_wallet_transfers"), "warm=%v", warm)
	}
}

// forEachWalletTransferDB runs fn with the feature on, on SQLite and, when
// MATCHA_TEST_POSTGRES_DSN / MATCHA_TEST_MYSQL_DSN point at throwaway servers,
// on those too. The tables start out empty.
func forEachWalletTransferDB(t *testing.T, fn func(t *testing.T, db *gorm.DB)) {
	t.Helper()
	for _, server := range []struct {
		name, env string
		dbType    common.DatabaseType
		dialect   func(dsn string) gorm.Dialector
	}{
		{"sqlite", "", common.DatabaseTypeSQLite, nil},
		{"postgres", "MATCHA_TEST_POSTGRES_DSN", common.DatabaseTypePostgreSQL, postgres.Open},
		{"mysql", "MATCHA_TEST_MYSQL_DSN", common.DatabaseTypeMySQL, mysql.Open},
	} {
		t.Run(server.name, func(t *testing.T) {
			db := setupWalletTransferControllerTest(t)
			if server.env != "" {
				dsn := os.Getenv(server.env)
				if dsn == "" {
					t.Skip(server.env + " not set")
				}
				var err error
				db, err = gorm.Open(server.dialect(dsn), &gorm.Config{})
				require.NoError(t, err)
				oldDB, oldLogDB := model.DB, model.LOG_DB
				model.DB, model.LOG_DB = db, db
				common.SetDatabaseTypes(server.dbType, server.dbType)
				t.Cleanup(func() {
					model.DB, model.LOG_DB = oldDB, oldLogDB
					common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
					if sqlDB, err := db.DB(); err == nil {
						_ = sqlDB.Close()
					}
				})
				for _, table := range []any{&model.User{}, &model.TopUp{}, &model.Log{}, &model.MatchaWalletTransfer{}, &model.MatchaWalletTip{}} {
					require.NoError(t, db.AutoMigrate(table))
					require.NoError(t, db.Unscoped().Where("1 = 1").Delete(table).Error)
				}
			}
			setMatchaOptionForTest(t, "matcha_concurrency.max_in_flight_per_user", "5", "5")
			setMatchaOptionForTest(t, "matcha_funding_precheck.enabled", "false", "true")
			enableWalletTransfer(t)
			fn(t, db)
		})
	}
}

func setMatchaOptionForTest(t *testing.T, key, value, restore string) {
	t.Helper()
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{key: value}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{key: restore})) })
}

// wtModelRequest sends a model request of the account through the real gate
// and returns its status; during runs while the request holds its slot.
func wtModelRequest(userId int, during func()) int {
	engine := gin.New()
	engine.POST("/v1/chat/completions", middleware.RouteTag("relay"), func(c *gin.Context) { c.Set("id", userId) },
		middleware.MatchaModelRequestGate(), func(c *gin.Context) { during() })
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	return recorder.Code
}

// A model request in progress may have started on the balance that would be
// transferred out. An answer already earned is given all the same.
func TestWalletTransferWaitsForModelRequests(t *testing.T) {
	const waiting = "camera-aaaaaaaaaaaaaaaa"
	forEachWalletTransferDB(t, func(t *testing.T, db *gorm.DB) {
		wtCtlUser(t, db, 7, 10*wtCtlUSD, 10)
		first, raw := wtCall(t, http.MethodPost, 7, wtBody(2*wtCtlUSD, wtCtlKey), "")
		require.True(t, first.Success, raw)

		require.Equal(t, http.StatusOK, wtModelRequest(7, func() {
			_, raw := wtCall(t, http.MethodPost, 7, wtBody(8*wtCtlUSD, waiting), "")
			assert.JSONEq(t, `{"success":false,"code":"wallet_transfer_requests_in_progress","message":"有请求还在进行，等它结束再转","data":null}`, raw)
			assert.Equal(t, 8*wtCtlUSD, wtQuota(t, db, 7))

			again, raw := wtCall(t, http.MethodPost, 7, wtBody(2*wtCtlUSD, wtCtlKey), "")
			require.True(t, again.Success, raw)
			assert.Equal(t, true, again.Data["replayed"])
			assert.Equal(t, first.Data["receipt"], again.Data["receipt"])
			assert.Equal(t, first.Data["signature"], again.Data["signature"])
			other, raw := wtCall(t, http.MethodPost, 7, wtBody(3*wtCtlUSD, wtCtlKey), "")
			assert.Equal(t, "wallet_transfer_idempotency_conflict", other.Code, raw)

			assert.Equal(t, 8*wtCtlUSD, wtQuota(t, db, 7))
			assert.Equal(t, int64(1), wtCount(t, db, "matcha_wallet_transfers"))
		}))

		// The refused request goes through once the model request is over.
		done, raw := wtCall(t, http.MethodPost, 7, wtBody(8*wtCtlUSD, waiting), "")
		require.True(t, done.Success, raw)
		assert.Equal(t, false, done.Data["replayed"])
		assert.Zero(t, wtQuota(t, db, 7))
	})
}

// The first request with a key can finish, and a model request start, between
// the retry's look for that key and its hold.
func TestWalletTransferRetryOvertakenByTheFirstRequest(t *testing.T) {
	forEachWalletTransferDB(t, func(t *testing.T, db *gorm.DB) {
		wtCtlUser(t, db, 7, 10*wtCtlUSD, 10)
		finish, modelRequest := make(chan struct{}), make(chan int, 1)
		looked := false
		require.NoError(t, db.Callback().Query().After("gorm:after_query").Register("test:overtake", func(tx *gorm.DB) {
			if looked || tx.Statement.Table != "matcha_wallet_transfers" {
				return
			}
			looked = true
			_, replayed, err := model.CreateWalletTransferOut(7, 4*wtCtlUSD, "matcha-camera", wtCtlKey, model.WalletTransferLimits{DailyLimitQuota: 50 * wtCtlUSD})
			assert.NoError(t, err)
			assert.False(t, replayed)
			started := make(chan struct{})
			go func() { modelRequest <- wtModelRequest(7, func() { close(started); <-finish }) }()
			select {
			case <-started:
			case status := <-modelRequest: // refused
				modelRequest <- status
			}
		}))
		r, raw := wtCall(t, http.MethodPost, 7, wtBody(4*wtCtlUSD, wtCtlKey), "")
		close(finish)
		assert.Equal(t, http.StatusOK, <-modelRequest)
		require.True(t, looked)
		require.True(t, r.Success, raw)
		assert.Equal(t, true, r.Data["replayed"])
		assert.Equal(t, 6*wtCtlUSD, wtQuota(t, db, 7))
		assert.Equal(t, int64(1), wtCount(t, db, "matcha_wallet_transfers"))
	})
}

// Model requests stay out while the balance moves, and get in again whatever
// became of the transfer.
func TestWalletTransferHoldsModelRequestsOnlyMeanwhile(t *testing.T) {
	forEachWalletTransferDB(t, func(t *testing.T, db *gorm.DB) {
		wtCtlUser(t, db, 7, 10*wtCtlUSD, 6)
		meanwhile := 0
		var interrupt func(tx *gorm.DB)
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:meanwhile", func(tx *gorm.DB) {
			if tx.Statement.Table == "matcha_wallet_transfers" {
				meanwhile = wtModelRequest(7, func() {})
				interrupt(tx)
			}
		}))
		transfer := func(quota int, key string) string {
			r, raw := wtCall(t, http.MethodPost, 7, wtBody(quota, "camera-"+strings.Repeat(key, 16)), "")
			assert.Equal(t, r.Success, r.Code == "", raw)
			return r.Code
		}
		for _, c := range []struct {
			name, code string
			quota      int
			dailyLimit string
			interrupt  func(tx *gorm.DB)
			moves      bool
		}{
			{"balance", "wallet_transfer_insufficient_balance", 11 * wtCtlUSD, "50", nil, false},
			{"paid", "wallet_transfer_exceeds_paid", 7 * wtCtlUSD, "50", nil, false},
			{"daily", "wallet_transfer_daily_limit", 2 * wtCtlUSD, "1", nil, false},
			{"database", "wallet_transfer_failed", 2 * wtCtlUSD, "50", func(tx *gorm.DB) { _ = tx.AddError(errors.New("injected")) }, true},
			{"panic", "", 2 * wtCtlUSD, "50", func(*gorm.DB) { panic("injected") }, true},
			{"success", "", 2 * wtCtlUSD, "50", func(*gorm.DB) {}, true},
		} {
			meanwhile, interrupt = 0, c.interrupt
			setWalletTransferOptionsForTest(t, map[string]string{"daily_limit": c.dailyLimit})
			if c.name == "panic" {
				assert.PanicsWithValue(t, "injected", func() { transfer(c.quota, c.name[:1]) })
			} else {
				assert.Equal(t, c.code, transfer(c.quota, c.name[:1]), c.name)
			}
			if c.moves {
				assert.Equal(t, http.StatusTooManyRequests, meanwhile, c.name)
			}
			assert.Equal(t, http.StatusOK, wtModelRequest(7, func() {}), "%s: nothing left behind", c.name)
			want := 10 * wtCtlUSD
			if c.name == "success" {
				want = 8 * wtCtlUSD
			}
			assert.Equal(t, want, wtQuota(t, db, 7), c.name)
		}
		// The refusal while a model request is in progress leaves nothing either.
		wtModelRequest(7, func() {
			assert.Equal(t, "wallet_transfer_requests_in_progress", transfer(wtCtlUSD, "w"))
			assert.Equal(t, http.StatusOK, wtModelRequest(7, func() {}))
		})
		assert.Equal(t, http.StatusOK, wtModelRequest(7, func() {}))
	})
}

// With matcha_concurrency.max_in_flight_per_user = 0 nobody knows whether a
// request is in progress: transfers are off, exactly when tips are.
func TestWalletTransferOffWhenRequestsAreNotCounted(t *testing.T) {
	forEachWalletTransferDB(t, func(t *testing.T, db *gorm.DB) {
		public, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		t.Setenv(common.MatchaPetsVoucherPublicKeysEnv, "v1:"+base64.RawURLEncoding.EncodeToString(public))
		setMatchaOptionForTest(t, "matcha_wallet_tip.enabled", "true", "false")
		wtCtlUser(t, db, 7, 10*wtCtlUSD, 10)
		first, raw := wtCall(t, http.MethodPost, 7, wtBody(wtCtlUSD, wtCtlKey), "")
		require.True(t, first.Success, raw)

		for limit, counted := range map[string]bool{"0": false, "-1": false, "1": true} {
			setMatchaOptionForTest(t, "matcha_concurrency.max_in_flight_per_user", limit, "5")
			_, transfers := walletTransferEnabled()
			_, tips := activeWalletTipLimits()
			assert.Equal(t, []bool{counted, counted}, []bool{transfers, tips}, limit)
		}

		setMatchaOptionForTest(t, "matcha_concurrency.max_in_flight_per_user", "0", "5")
		for _, body := range []string{wtBody(wtCtlUSD, "camera-aaaaaaaaaaaaaaaa"), wtBody(wtCtlUSD, wtCtlKey), "not json"} {
			r, raw := wtCall(t, http.MethodPost, 7, body, "")
			assert.Equal(t, "wallet_transfer_disabled", r.Code, raw)
		}
		assert.Equal(t, 9*wtCtlUSD, wtQuota(t, db, 7))
		assert.Equal(t, int64(1), wtCount(t, db, "matcha_wallet_transfers"))
		// As with tips, a transfer already made can still be asked for.
		q, raw := wtCall(t, http.MethodGet, 7, "", wtCtlKey)
		require.True(t, q.Success, raw)
		assert.Equal(t, first.Data["receipt"], q.Data["receipt"])
	})
}
