package router

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Fork tests for tipping through the real API router: sign-in session, the
// site's own second confirmation, a signed voucher, then the tip.

const (
	tipUSD      = 500000
	tipPath     = "/api/user/self/wallet/tips"
	tipPassword = "tip-test-password"
	tipPet      = "pet_abcdefghijkl"
)

type tipRouterTest struct {
	t      *testing.T
	engine *gin.Engine
	key    ed25519.PrivateKey
	nextId int
}

type tipTestUser struct {
	id       int
	name     string
	publicId string
	session  string
}

func newTipRouterTest(t *testing.T) *tipRouterTest {
	t.Helper()
	require.NoError(t, i18n.Init())
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}, &model.UserAccessToken{}, &model.AuditLog{}, &model.AuthFlow{}, &model.TwoFA{},
		&model.TwoFABackupCode{}, &model.PasskeyCredential{}, &model.UserOAuthBinding{}, &model.TopUp{}, &model.Log{}, &model.SubscriptionOrder{},
		&model.MatchaWalletTransfer{}, &model.MatchaPublicId{}, &model.MatchaWalletTip{}))
	oldUnit, oldPrice, oldEncryption := common.QuotaPerUnit, operation_setting.Price, common.PasswordLoginEncryptionEnabled
	common.QuotaPerUnit, operation_setting.Price, common.PasswordLoginEncryptionEnabled = tipUSD, 7, false
	t.Cleanup(func() {
		common.QuotaPerUnit, operation_setting.Price, common.PasswordLoginEncryptionEnabled = oldUnit, oldPrice, oldEncryption
	})
	setOptionForTest(t, "matcha_concurrency.max_in_flight_per_user", "5", "0")
	setOptionForTest(t, "matcha_wallet_tip.enabled", "true", "false")
	public, private, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	t.Setenv(common.MatchaPetsVoucherPublicKeysEnv, "v1:"+base64.RawURLEncoding.EncodeToString(public))
	engine := gin.New()
	SetApiRouter(engine)
	return &tipRouterTest{t: t, engine: engine, key: private, nextId: int(time.Now().UnixNano()/1000%1_000_000_000) + 1000}
}

// user creates an account with a balance paid for four days ago. Every account
// gets a fresh id, so the per-account request limits of one test do not reach
// another.
func (s *tipRouterTest) user(role int, paidUSD int) tipTestUser {
	s.t.Helper()
	s.nextId++
	id := s.nextId
	password, err := common.Password2Hash(tipPassword)
	require.NoError(s.t, err)
	name := "tipper" + strconv.Itoa(id)
	require.NoError(s.t, model.DB.Create(&model.User{Id: id, Username: name, Password: password, Role: role, Group: "default",
		Status: common.UserStatusEnabled, AuthVersion: 1, AffCode: "tip" + strconv.Itoa(id), Quota: paidUSD * tipUSD}).Error)
	if paidUSD > 0 {
		at := time.Now().Unix() - 4*24*60*60
		require.NoError(s.t, model.DB.Create(&model.TopUp{UserId: id, Amount: int64(paidUSD), Money: float64(paidUSD) * 7, TradeNo: "TIP" + strconv.Itoa(id),
			PaymentProvider: model.PaymentProviderEpay, Status: common.TopUpStatusSuccess, CreateTime: at, CompleteTime: at}).Error)
	}
	publicId, err := model.EnsureMatchaPublicId(id)
	require.NoError(s.t, err)
	bundle, err := service.CreateLoginSession(id, "password", "127.0.0.1", "tip-test")
	require.NoError(s.t, err)
	return tipTestUser{id, name, publicId, bundle.AccessToken}
}

func (s *tipRouterTest) send(method, path, credential string, userId int, proof, body string) (int, string) {
	s.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+credential)
	request.Header.Set("New-Api-User", strconv.Itoa(userId))
	request.Header.Set("Content-Type", "application/json")
	if proof != "" {
		request.Header.Set("X-Security-Proof", proof)
	}
	recorder := httptest.NewRecorder()
	s.engine.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func (s *tipRouterTest) voucherClaims(payer, payee tipTestUser) jwt.MapClaims {
	now := time.Now().Unix()
	return jwt.MapClaims{
		"iss": "desk-pets", "aud": "new-api-tip", "jti": "tv_" + common.GetRandomString(22), "iat": now, "exp": now + 600,
		"payer": payer.publicId, "payee": payee.publicId, "pet_id": tipPet, "pet_version": 2, "pet_name": "小抹茶", "author_name": "抹茶画师",
	}
}

func (s *tipRouterTest) sign(claims jwt.MapClaims) string {
	s.t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["typ"], token.Header["kid"] = "matcha-tip-voucher+jwt", "v1"
	raw, err := token.SignedString(s.key)
	require.NoError(s.t, err)
	return raw
}

func tipBody(voucher string, quota int, key string) string {
	return fmt.Sprintf(`{"voucher":%q,"quota":%d,"idempotency_key":%q}`, voucher, quota, key)
}

func tipContext(payee tipTestUser, quota int, key string) string {
	return fmt.Sprintf(`{"payee":%q,"quota":%d,"pet_id":%q,"idempotency_key":%q}`, payee.publicId, quota, tipPet, key)
}

// confirm asks for the second confirmation with the password.
func (s *tipRouterTest) confirm(user tipTestUser, scope, context string) string {
	s.t.Helper()
	status, body := s.send(http.MethodPost, "/api/verify", user.session, user.id, "",
		fmt.Sprintf(`{"method":"password","password":%q,"scope":%q,"context":%s}`, tipPassword, scope, context))
	require.Equal(s.t, http.StatusOK, status, body)
	proof := gjson.Get(body, "data.proof_token").String()
	require.NotEmpty(s.t, proof, body)
	return proof
}

// tip does what a client does: voucher, confirmation, request.
func (s *tipRouterTest) tip(payer, payee tipTestUser, quota int, key string) string {
	s.t.Helper()
	proof := s.confirm(payer, "wallet.tip", tipContext(payee, quota, key))
	status, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, tipBody(s.sign(s.voucherClaims(payer, payee)), quota, key))
	require.Equal(s.t, http.StatusOK, status, body)
	return body
}

func (s *tipRouterTest) quota(user tipTestUser) int {
	s.t.Helper()
	quota, err := model.GetUserQuota(user.id, true)
	require.NoError(s.t, err)
	return quota
}

func (s *tipRouterTest) rows() int64 {
	s.t.Helper()
	var count int64
	require.NoError(s.t, model.DB.Model(&model.MatchaWalletTip{}).Count(&count).Error)
	return count
}

func (s *tipRouterTest) accessToken(user tipTestUser, scopes ...string) string {
	s.t.Helper()
	suffix, err := common.GenerateRandomCharsKey(43)
	require.NoError(s.t, err)
	raw := model.AccessTokenPrefix + suffix
	token := model.UserAccessToken{Name: "tip", TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
	require.NoError(s.t, token.SetScopes(scopes))
	require.NoError(s.t, model.CreateUserAccessToken(user.id, &token, service.AccessTokenMaxPerUser))
	return raw
}

func tipKey(name string) string { return "tip-key-" + name + strings.Repeat("0", 16) }

func TestWalletTipWholeWay(t *testing.T) {
	s := newTipRouterTest(t)
	payer, author := s.user(common.RoleCommonUser, 10), s.user(common.RoleCommonUser, 0)

	_, body := s.send(http.MethodGet, tipPath+"/allowance", payer.session, payer.id, "", "")
	assert.JSONEq(t, `{"success":true,"message":"","data":{"enabled":true,"frozen":false,"quota_per_unit":500000,"balance":5000000,
		"available":5000000,"max_now":2500000,"min_quota":50000,"max_quota":2500000,"today_remaining":5000000,"month_remaining":25000000,
		"same_author_per_day":3,"paid_hold_hours":72,"requests_in_progress":false}}`, body)

	claims := s.voucherClaims(payer, author)
	proof := s.confirm(payer, "wallet.tip", tipContext(author, 2*tipUSD, tipKey("a")))
	request := tipBody(s.sign(claims), 2*tipUSD, tipKey("a"))
	status, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, request)
	require.Equal(t, http.StatusOK, status, body)
	tipId := gjson.Get(body, "data.tip_id").String()
	require.Regexp(t, `^tip_[a-z2-7]{20}$`, tipId)
	createdAt := gjson.Get(body, "data.created_at").Raw
	answer := func(replayed bool) string {
		return fmt.Sprintf(`{"success":true,"message":"","data":{"tip_id":%q,"quota":1000000,"quota_per_unit":500000,"status":"success","reversed_quota":0,
			"pet_id":%q,"pet_version":2,"pet_name":"小抹茶","author_name":"抹茶画师","balance_after":4000000,"created_at":%s,"replayed":%v}}`,
			tipId, tipPet, createdAt, replayed)
	}
	assert.JSONEq(t, answer(false), body)

	// The answer got lost: the same request again, without a new confirmation,
	// and even after the voucher expired.
	_, body = s.send(http.MethodPost, tipPath, payer.session, payer.id, "", request)
	assert.JSONEq(t, answer(true), body)
	claims["iat"], claims["exp"] = time.Now().Unix()-7200, time.Now().Unix()-6600
	_, body = s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, tipBody(s.sign(claims), 2*tipUSD, tipKey("a")))
	assert.JSONEq(t, answer(true), body)
	_, body = s.send(http.MethodPost, tipPath, payer.session, payer.id, "", tipBody(s.sign(claims), 2*tipUSD+1, tipKey("a")))
	assert.Equal(t, "wallet_tip_idempotency_conflict", gjson.Get(body, "code").String(), body)
	_, body = s.send(http.MethodGet, tipPath+"/by-key/"+tipKey("a"), payer.session, payer.id, "", "")
	assert.JSONEq(t, answer(true), body)
	assert.Equal(t, 8*tipUSD, s.quota(payer))
	assert.Equal(t, 2*tipUSD, s.quota(author))
	assert.EqualValues(t, 1, s.rows())

	// Someone else's key is not found, for the author too.
	for _, other := range []tipTestUser{author, s.user(common.RoleCommonUser, 0)} {
		_, body = s.send(http.MethodGet, tipPath+"/by-key/"+tipKey("a"), other.session, other.id, "", "")
		assert.Equal(t, "wallet_tip_not_found", gjson.Get(body, "code").String(), body)
	}

	_, body = s.send(http.MethodGet, tipPath, payer.session, payer.id, "", "")
	assert.Equal(t, "抹茶画师", gjson.Get(body, "data.items.0.author_name").String(), body)
	assert.NotContains(t, body, author.publicId)
	assert.NotContains(t, body, author.name)
	_, body = s.send(http.MethodGet, tipPath+"?direction=received", payer.session, payer.id, "", "")
	assert.JSONEq(t, `{"success":true,"message":"","data":{"items":[],"next_cursor":null}}`, body)

	// Everything the author can read: nothing about who paid.
	_, received := s.send(http.MethodGet, tipPath+"?direction=received", author.session, author.id, "", "")
	assert.JSONEq(t, fmt.Sprintf(`{"success":true,"message":"","data":{"next_cursor":null,"items":[{"tip_id":%q,"quota":1000000,"quota_per_unit":500000,
		"status":"success","reversed_quota":0,"pet_id":%q,"pet_version":2,"pet_name":"小抹茶","created_at":%s}]}}`, tipId, tipPet, createdAt), received)
	_, logs := s.send(http.MethodGet, "/api/log/self?p=1&page_size=50", author.session, author.id, "", "")
	assert.Contains(t, logs, tipId)
	_, sentByAuthor := s.send(http.MethodGet, tipPath, author.session, author.id, "", "")
	for _, readable := range []string{received, logs, sentByAuthor} {
		for _, secret := range []string{payer.name, payer.publicId, strconv.Itoa(payer.id), tipKey("a"), claims["jti"].(string)} {
			assert.NotContains(t, readable, secret)
		}
	}

	for _, query := range []string{"?direction=x", "?limit=0", "?limit=51", "?limit=x", "?cursor=x"} {
		_, body = s.send(http.MethodGet, tipPath+query, payer.session, payer.id, "", "")
		assert.Equal(t, "wallet_tip_invalid_request", gjson.Get(body, "code").String(), query+body)
	}
}

// Any single thing missing or wrong is the same as switched off.
func TestWalletTipIsOffUnlessEverythingIsRight(t *testing.T) {
	s := newTipRouterTest(t)
	goodKeys := "v1:" + base64.RawURLEncoding.EncodeToString(s.key.Public().(ed25519.PublicKey))
	author := s.user(common.RoleCommonUser, 0)
	giver := s.user(common.RoleCommonUser, 5)
	s.tip(giver, author, tipUSD, tipKey("before"))

	option := func(key, bad, good string) func(t *testing.T) {
		return func(t *testing.T) { setOptionForTest(t, key, bad, good) }
	}
	for name, breakIt := range map[string]func(t *testing.T){
		"switched off":       option("matcha_wallet_tip.enabled", "false", "true"),
		"switch not a bool":  option("matcha_wallet_tip.enabled", "TRUE ", "true"),
		"limit not a number": option("matcha_wallet_tip.daily_usd", "ten", "10"),
		"limit negative":     option("matcha_wallet_tip.monthly_usd", "-1", "50"),
		"limit too high":     option("matcha_wallet_tip.max_cents", "5001", "500"),
		"limit fractional":   option("matcha_wallet_tip.min_cents", "0.5", "10"),
		"limit empty":        option("matcha_wallet_tip.payee_daily_usd", "", "50"),
		"min above max":      option("matcha_wallet_tip.min_cents", "501", "10"),
		"holding too long":   option("matcha_wallet_tip.paid_hold_hours", "721", "72"),
		"requests uncounted": option("matcha_concurrency.max_in_flight_per_user", "0", "5"),
		"no voucher key":     func(t *testing.T) { t.Setenv(common.MatchaPetsVoucherPublicKeysEnv, "") },
		"broken voucher key": func(t *testing.T) { t.Setenv(common.MatchaPetsVoucherPublicKeysEnv, goodKeys[:len(goodKeys)-2]) },
		"three voucher keys": func(t *testing.T) {
			t.Setenv(common.MatchaPetsVoucherPublicKeysEnv, goodKeys+",v2:"+goodKeys[3:]+",v3:"+goodKeys[3:])
		},
		"batch update": func(t *testing.T) {
			common.BatchUpdateEnabled = true
			t.Cleanup(func() { common.BatchUpdateEnabled = false })
		},
		"fractional quota unit": func(t *testing.T) {
			common.QuotaPerUnit = 500000.5
			t.Cleanup(func() { common.QuotaPerUnit = tipUSD })
		},
	} {
		t.Run(name, func(t *testing.T) {
			payer := s.user(common.RoleCommonUser, 10)
			proof := s.confirm(payer, "wallet.tip", tipContext(author, tipUSD, tipKey("off")))
			request := tipBody(s.sign(s.voucherClaims(payer, author)), tipUSD, tipKey("off"))
			rows, authorBefore := s.rows(), s.quota(author)
			breakIt(t)
			status, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, request)
			assert.Equal(t, http.StatusOK, status)
			assert.JSONEq(t, `{"success":false,"code":"wallet_tip_disabled","message":"打赏暂未开放","data":null}`, body)
			_, body = s.send(http.MethodGet, tipPath+"/allowance", payer.session, payer.id, "", "")
			assert.JSONEq(t, `{"success":true,"code":"wallet_tip_disabled","message":"","data":{"enabled":false}}`, body)
			assert.Equal(t, 10*tipUSD, s.quota(payer))
			assert.Equal(t, authorBefore, s.quota(author))
			assert.Equal(t, rows, s.rows())

			// Earlier tips stay visible.
			_, body = s.send(http.MethodGet, tipPath+"/by-key/"+tipKey("before"), giver.session, giver.id, "", "")
			assert.True(t, gjson.Get(body, "success").Bool(), body)
			_, body = s.send(http.MethodGet, tipPath, giver.session, giver.id, "", "")
			assert.EqualValues(t, 1, gjson.Get(body, "data.items.#").Int(), body)
		})
	}
	// Repaired, the same accounts can tip.
	assert.True(t, gjson.Get(s.tip(s.user(common.RoleCommonUser, 5), author, tipUSD, tipKey("on")), "success").Bool())
}

func TestWalletTipVoucherCannotBeBentOrReused(t *testing.T) {
	s := newTipRouterTest(t)
	author, thief := s.user(common.RoleCommonUser, 0), s.user(common.RoleCommonUser, 10)
	now := time.Now().Unix()
	try := func(t *testing.T, payer tipTestUser, voucher, wantCode string) {
		t.Helper()
		rows := s.rows()
		proof := s.confirm(payer, "wallet.tip", tipContext(author, tipUSD, tipKey("v")))
		status, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, tipBody(voucher, tipUSD, tipKey("v")))
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, wantCode, gjson.Get(body, "code").String(), body)
		assert.Equal(t, 10*tipUSD, s.quota(payer))
		assert.Equal(t, rows, s.rows())
	}
	for name, change := range map[string]func(jwt.MapClaims){
		"expired":         func(c jwt.MapClaims) { c["iat"], c["exp"] = now-631, now-31 },
		"from the future": func(c jwt.MapClaims) { c["iat"], c["exp"] = now+90, now+600 },
		"lives too long":  func(c jwt.MapClaims) { c["exp"] = now + 700 },
		"no expiry":       func(c jwt.MapClaims) { delete(c, "exp") },
		"other issuer":    func(c jwt.MapClaims) { c["iss"] = "new-api" },
		"other audience":  func(c jwt.MapClaims) { c["aud"] = "matcha-desk-pets" },
		"other payer":     func(c jwt.MapClaims) { c["payer"] = thief.publicId },
		"no author name":  func(c jwt.MapClaims) { delete(c, "author_name") },
		"account number":  func(c jwt.MapClaims) { c["payee"] = strconv.Itoa(author.id) },
	} {
		t.Run(name, func(t *testing.T) {
			payer := s.user(common.RoleCommonUser, 10)
			claims := s.voucherClaims(payer, author)
			change(claims)
			try(t, payer, s.sign(claims), "wallet_tip_voucher_invalid")
		})
	}
	t.Run("contents changed after signing", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		parts := strings.Split(s.sign(s.voucherClaims(payer, author)), ".")
		claims, err := json.Marshal(s.voucherClaims(payer, thief))
		require.NoError(t, err)
		try(t, payer, parts[0]+"."+base64.RawURLEncoding.EncodeToString(claims)+"."+parts[2], "wallet_tip_voucher_invalid")
		for _, garbage := range []string{"", "a.b.c", strings.Repeat("a", 5000)} {
			try(t, payer, garbage, "wallet_tip_voucher_invalid")
		}
	})
	t.Run("one voucher makes one tip", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		voucher := s.sign(s.voucherClaims(payer, author))
		for i, want := range []string{"", "wallet_tip_voucher_used"} {
			key := tipKey("once" + strconv.Itoa(i))
			proof := s.confirm(payer, "wallet.tip", tipContext(author, tipUSD, key))
			_, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, tipBody(voucher, tipUSD, key))
			assert.Equal(t, want, gjson.Get(body, "code").String(), body)
		}
		assert.Equal(t, 9*tipUSD, s.quota(payer))
	})
	t.Run("own pet", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		_, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, "x", tipBody(s.sign(s.voucherClaims(payer, payer)), tipUSD, tipKey("self")))
		assert.Equal(t, "wallet_tip_self", gjson.Get(body, "code").String(), body)
	})
}

func TestWalletTipConfirmationOpensOnlyThisTip(t *testing.T) {
	s := newTipRouterTest(t)
	author, second := s.user(common.RoleCommonUser, 0), s.user(common.RoleCommonUser, 0)
	try := func(t *testing.T, payer tipTestUser, proof, wantCode string) {
		t.Helper()
		status, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, tipBody(s.sign(s.voucherClaims(payer, author)), tipUSD, tipKey("p")))
		assert.Equal(t, http.StatusForbidden, status, body)
		assert.Equal(t, wantCode, gjson.Get(body, "code").String(), body)
		assert.Equal(t, 10*tipUSD, s.quota(payer))
	}
	t.Run("missing", func(t *testing.T) {
		try(t, s.user(common.RoleCommonUser, 10), "", "SECURITY_PROOF_REQUIRED")
	})
	t.Run("for something else", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		for name, context := range map[string]string{
			"amount": tipContext(author, tipUSD/2, tipKey("p")),
			"author": tipContext(second, tipUSD, tipKey("p")),
			"pet":    strings.Replace(tipContext(author, tipUSD, tipKey("p")), tipPet, "pet_lkjihgfedcba", 1),
			"key":    tipContext(author, tipUSD, tipKey("q")),
		} {
			t.Log(name)
			try(t, payer, s.confirm(payer, "wallet.tip", context), "SECURITY_PROOF_CONTEXT_MISMATCH")
		}
	})
	t.Run("from another operation, and used for one", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		try(t, payer, s.confirm(payer, "account.password.change", "{}"), "SECURITY_PROOF_SCOPE_MISMATCH")
		proof := s.confirm(payer, "wallet.tip", tipContext(author, tipUSD, tipKey("p")))
		status, body := s.send(http.MethodDelete, "/api/user/self", payer.session, payer.id, proof, "")
		assert.Equal(t, http.StatusForbidden, status, body)
		assert.Equal(t, "SECURITY_PROOF_SCOPE_MISMATCH", gjson.Get(body, "code").String(), body)
	})
	t.Run("of another account", func(t *testing.T) {
		payer, other := s.user(common.RoleCommonUser, 10), s.user(common.RoleCommonUser, 10)
		try(t, payer, s.confirm(other, "wallet.tip", tipContext(author, tipUSD, tipKey("p"))), "SECURITY_PROOF_INVALID")
	})
	t.Run("twice", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		proof := s.confirm(payer, "wallet.tip", tipContext(author, tipUSD, tipKey("p")))
		yes, no := true, false
		_, err := model.SetWalletTipFreeze(payer.id, common.RoleRootUser, &yes, nil)
		require.NoError(t, err)
		_, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, tipBody(s.sign(s.voucherClaims(payer, author)), tipUSD, tipKey("p")))
		assert.Equal(t, "wallet_tip_frozen", gjson.Get(body, "code").String(), body)
		_, err = model.SetWalletTipFreeze(payer.id, common.RoleRootUser, &no, nil)
		require.NoError(t, err)
		try(t, payer, proof, "SECURITY_PROOF_CONSUMED")
	})
	t.Run("the same request sent again while the first runs", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		proof := s.confirm(payer, "wallet.tip", tipContext(author, tipUSD, tipKey("p")))
		request := tipBody(s.sign(s.voucherClaims(payer, author)), tipUSD, tipKey("p"))
		bodies := make([]string, 6)
		var wg sync.WaitGroup
		for i := range bodies {
			wg.Go(func() { _, bodies[i] = s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, request) })
		}
		wg.Wait()
		made := 0
		for _, body := range bodies {
			assert.True(t, gjson.Get(body, "success").Bool(), body)
			assert.Equal(t, gjson.Get(bodies[0], "data.tip_id").String(), gjson.Get(body, "data.tip_id").String())
			if !gjson.Get(body, "data.replayed").Bool() {
				made++
			}
		}
		assert.Equal(t, 1, made)
		assert.Equal(t, 9*tipUSD, s.quota(payer))
	})
	t.Run("malformed context", func(t *testing.T) {
		payer := s.user(common.RoleCommonUser, 10)
		good := tipContext(author, tipUSD, tipKey("p"))
		for _, context := range []string{"null", "{}", strings.Replace(good, "{", `{"extra":1,`, 1), strings.Replace(good, "500000", "0", 1),
			strings.Replace(good, "500000", "1.5", 1), strings.Replace(good, author.publicId, "7", 1), strings.Replace(good, tipPet, "pet_x", 1)} {
			status, body := s.send(http.MethodPost, "/api/verify", payer.session, payer.id, "",
				fmt.Sprintf(`{"method":"password","password":%q,"scope":"wallet.tip","context":%s}`, tipPassword, context))
			assert.False(t, status == http.StatusOK && gjson.Get(body, "success").Bool(), context+body)
		}
	})
}

func TestWalletTipRequestRefusals(t *testing.T) {
	s := newTipRouterTest(t)
	author := s.user(common.RoleCommonUser, 0)
	payer := s.user(common.RoleCommonUser, 10)
	voucher := s.sign(s.voucherClaims(payer, author))
	good := tipBody(voucher, tipUSD, tipKey("r"))
	for _, body := range []string{"", "not json", "[]", strings.Replace(good, "500000", "1.5", 1), strings.Replace(good, "500000", `"500000"`, 1),
		strings.Replace(good, "500000", "-1", 1), strings.Replace(good, "500000", "99999999999999999999", 1), tipBody(voucher, tipUSD, "short")} {
		_, answer := s.send(http.MethodPost, tipPath, payer.session, payer.id, "", body)
		assert.Equal(t, "wallet_tip_invalid_request", gjson.Get(answer, "code").String(), body+answer)
	}

	payer = s.user(common.RoleCommonUser, 10)
	_, answer := s.send(http.MethodPost, tipPath, payer.session, payer.id, "", `{"pad":"`+strings.Repeat("x", 9000)+`"}`)
	assert.Equal(t, "wallet_tip_invalid_request", gjson.Get(answer, "code").String(), answer)
	for quota, key := range map[int]string{tipUSD/10 - 1: "small", 5*tipUSD + 1: "large"} {
		body := s.tip(payer, author, quota, tipKey(key))
		assert.Equal(t, "wallet_tip_amount_out_of_range", gjson.Get(body, "code").String(), body)
		assert.EqualValues(t, tipUSD/10, gjson.Get(body, "data.min_quota").Int())
	}
	s.tip(payer, author, 4*tipUSD, tipKey("one"))
	s.tip(payer, author, 4*tipUSD, tipKey("two"))
	body := s.tip(payer, author, 3*tipUSD, tipKey("three"))
	assert.Equal(t, "wallet_tip_insufficient_balance", gjson.Get(body, "code").String(), body)
	assert.JSONEq(t, `{"available":1000000,"today_remaining":1000000,"month_remaining":21000000}`, gjson.Get(body, "data").Raw)
	require.NoError(t, model.IncreaseUserQuota(payer.id, 5*tipUSD, true))
	body = s.tip(payer, author, 3*tipUSD, tipKey("four"))
	assert.Equal(t, "wallet_tip_exceeds_paid", gjson.Get(body, "code").String(), body)
	s.tip(payer, author, tipUSD/2, tipKey("five"))
	body = s.tip(payer, author, tipUSD/2, tipKey("six"))
	assert.Equal(t, "wallet_tip_daily_limit", gjson.Get(body, "code").String(), body)
	assert.Equal(t, "same_author", gjson.Get(body, "data.limit").String(), body)
	assert.EqualValues(t, 3, s.rows())

	// The eleventh request of a minute is refused, by account.
	var status int
	for range 11 {
		status, _ = s.send(http.MethodPost, tipPath, payer.session, payer.id, "", "")
	}
	assert.Equal(t, http.StatusTooManyRequests, status)
}

// A model request in progress may have started on the balance that would be
// tipped away.
func TestWalletTipWaitsForModelRequests(t *testing.T) {
	s := newTipRouterTest(t)
	setOptionForTest(t, "matcha_funding_precheck.enabled", "false", "true")
	author, payer := s.user(common.RoleCommonUser, 0), s.user(common.RoleCommonUser, 10)
	started, finish := make(chan struct{}), make(chan struct{})
	s.engine.POST("/test/model", middleware.RouteTag("relay"), func(c *gin.Context) { c.Set("id", payer.id) }, middleware.MatchaModelRequestGate(), func(c *gin.Context) {
		close(started)
		<-finish
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/test/model", nil))
	}()
	<-started
	proof := s.confirm(payer, "wallet.tip", tipContext(author, tipUSD, tipKey("busy")))
	request := tipBody(s.sign(s.voucherClaims(payer, author)), tipUSD, tipKey("busy"))
	_, body := s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, request)
	assert.Equal(t, "wallet_tip_requests_in_progress", gjson.Get(body, "code").String(), body)
	_, body = s.send(http.MethodGet, tipPath+"/allowance", payer.session, payer.id, "", "")
	assert.True(t, gjson.Get(body, "data.requests_in_progress").Bool(), body)
	assert.Zero(t, s.rows())
	close(finish)
	<-done
	// The refusal did not spend the confirmation.
	_, body = s.send(http.MethodPost, tipPath, payer.session, payer.id, proof, request)
	assert.True(t, gjson.Get(body, "success").Bool(), body)
	assert.Zero(t, middleware.MatchaInFlightRequests(payer.id))
}

func TestWalletTipPermissions(t *testing.T) {
	s := newTipRouterTest(t)
	payer, author := s.user(common.RoleCommonUser, 10), s.user(common.RoleCommonUser, 0)
	admin, root := s.user(common.RoleAdminUser, 10), s.user(common.RoleRootUser, 0)
	tipId := gjson.Get(s.tip(payer, author, 2*tipUSD, tipKey("a")), "data.tip_id").String()
	adminTip := gjson.Get(s.tip(admin, author, 2*tipUSD, tipKey("a")), "data.tip_id").String()

	// No access token reaches the user routes, whatever its scopes.
	everything := s.accessToken(payer, "profile:read", "profile:write", "wallet:read", "billing:read")
	for _, route := range [][2]string{{http.MethodPost, ""}, {http.MethodGet, ""}, {http.MethodGet, "/allowance"}, {http.MethodGet, "/by-key/" + tipKey("a")}} {
		status, body := s.send(route[0], tipPath+route[1], everything, payer.id, "", "{}")
		assert.Equal(t, http.StatusForbidden, status, body)
		status, _ = s.send(route[0], tipPath+route[1], "", payer.id, "", "{}")
		assert.Equal(t, http.StatusUnauthorized, status)
	}

	status, body := s.send(http.MethodPost, "/api/verify", everything, payer.id, "",
		fmt.Sprintf(`{"method":"password","password":%q,"scope":"wallet.tip","context":%s}`, tipPassword, tipContext(author, tipUSD, tipKey("pat"))))
	assert.Equal(t, http.StatusForbidden, status, "nor gets a confirmation: "+body)

	const adminPath = "/api/matcha/wallet-tips/admin"
	freeze := fmt.Sprintf(`{"user_id":%d,"send":true}`, payer.id)
	routes := []struct{ method, path, body, scope string }{
		{http.MethodPost, "/" + tipId + "/reverse", `{"reason":"退款"}`, "user:write"},
		{http.MethodPost, "/freeze", freeze, "user:write"},
		{http.MethodGet, "/summary", "", "billing:read"},
	}
	for _, route := range routes {
		status, body := s.send(route.method, adminPath+route.path, payer.session, payer.id, "", route.body)
		assert.Equal(t, http.StatusForbidden, status, body)
		status, body = s.send(route.method, adminPath+route.path, s.accessToken(admin, "profile:read"), admin.id, "", route.body)
		assert.Equal(t, http.StatusForbidden, status, body)
	}
	assert.Equal(t, 8*tipUSD, s.quota(payer), "nothing happened")

	for _, bad := range []string{"", "{}", `{"reason":"  "}`, `{"reason":"` + strings.Repeat("长", 201) + `"}`} {
		_, body := s.send(http.MethodPost, adminPath+"/"+tipId+"/reverse", admin.session, admin.id, "", bad)
		assert.Equal(t, "wallet_tip_invalid_request", gjson.Get(body, "code").String(), body)
	}
	_, body = s.send(http.MethodPost, adminPath+"/"+adminTip+"/reverse", admin.session, admin.id, "", `{"reason":"自己的"}`)
	assert.Equal(t, "wallet_tip_forbidden", gjson.Get(body, "code").String(), body)
	_, body = s.send(http.MethodPost, adminPath+"/"+adminTip+"/reverse", root.session, root.id, "", `{"reason":"站长撤销"}`)
	assert.EqualValues(t, 2*tipUSD, gjson.Get(body, "data.reversed_quota").Int(), body)

	for _, route := range routes {
		status, body := s.send(route.method, adminPath+route.path, s.accessToken(admin, route.scope), admin.id, "", route.body)
		assert.Equal(t, http.StatusOK, status)
		assert.True(t, gjson.Get(body, "success").Bool(), body)
	}
	assert.Equal(t, 10*tipUSD, s.quota(payer))
	assert.Zero(t, s.quota(author))
	_, body = s.send(http.MethodPost, adminPath+"/"+tipId+"/reverse", admin.session, admin.id, "", `{"reason":"再来"}`)
	assert.Equal(t, "wallet_tip_already_reversed", gjson.Get(body, "code").String(), body)
	_, body = s.send(http.MethodGet, tipPath+"/allowance", payer.session, payer.id, "", "")
	assert.True(t, gjson.Get(body, "data.frozen").Bool(), body)
	assert.Zero(t, gjson.Get(body, "data.max_now").Int(), body)
	for _, bad := range []string{"", `{"user_id":1}`, `{"user_id":0,"send":true}`, `{"user_id":1,"send":"yes"}`} {
		_, body = s.send(http.MethodPost, adminPath+"/freeze", admin.session, admin.id, "", bad)
		assert.Equal(t, "wallet_tip_invalid_request", gjson.Get(body, "code").String(), body)
	}
	_, body = s.send(http.MethodPost, adminPath+"/freeze", admin.session, admin.id, "", `{"user_id":999999999,"send":true}`)
	assert.Equal(t, "wallet_tip_not_found", gjson.Get(body, "code").String(), body)

	// Reversed tips stay in both lists, the author's still without the payer.
	_, body = s.send(http.MethodGet, tipPath+"?direction=received", author.session, author.id, "", "")
	assert.Equal(t, `["reversed","reversed"]`, gjson.Get(body, "data.items.#.status").Raw)
	_, logs := s.send(http.MethodGet, "/api/log/self?p=1&page_size=50", author.session, author.id, "", "")
	for _, secret := range []string{payer.name, payer.publicId, admin.name, admin.publicId, "退款", "站长撤销"} {
		assert.NotContains(t, body+logs, secret)
	}

	// Every attempt an administrator was allowed to make is in the audit log.
	var audits []model.AuditLog
	require.NoError(t, model.LOG_DB.Where("action LIKE ?", "matcha_wallet_tip.%").Order("id").Find(&audits).Error)
	outcomes := map[string]int{}
	for _, audit := range audits {
		outcomes[fmt.Sprint(audit.Action, " ", audit.Success)]++
		assert.Contains(t, []int{admin.id, root.id}, audit.UserId)
	}
	assert.Equal(t, map[string]int{
		"matcha_wallet_tip.reverse true": 2, "matcha_wallet_tip.reverse false": 6,
		"matcha_wallet_tip.freeze true": 1, "matcha_wallet_tip.freeze false": 5,
	}, outcomes)
}
