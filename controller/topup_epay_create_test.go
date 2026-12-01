package controller

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Fork tests for starting Epay RSA orders on the server: what the gateway
// receives, what the buyer and the log see, and what happens to the order.
// The gateway is a local fake; no test talks to a real one.

const fakeEpayGatewayJumpURL = "https://cashier.example.com/pay/jump/2027/?sitename=%CE%D2&a=1&a=2&b"

type fakeEpayGateway struct {
	keys   matchaEpayRSATestKeys
	mu     sync.Mutex
	orders []url.Values
	// onOrder runs while the order request is being served.
	onOrder func(order url.Values)
	// reply writes the response; nil answers with fakeEpayGatewayJumpURL.
	reply func(w http.ResponseWriter, r *http.Request)
}

// startFakeEpayGateway points PayAddress at a local gateway that accepts only
// orders signed with the merchant key.
func startFakeEpayGateway(t *testing.T, keys matchaEpayRSATestKeys) *fakeEpayGateway {
	t.Helper()
	g := &fakeEpayGateway{keys: keys}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/pay/create" || r.URL.RawQuery != "" || r.ParseForm() != nil {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		order := r.PostForm
		params := map[string]string{}
		for name := range order {
			params[name] = order.Get(name)
		}
		if !matchaEpaySignatureMatches(&keys.merchant.PublicKey, params) {
			g.answer(t, w, keys.platform, map[string]string{"code": "-1", "msg": "RSA签名校验失败"})
			return
		}
		g.mu.Lock()
		g.orders = append(g.orders, order)
		onOrder, reply := g.onOrder, g.reply
		g.mu.Unlock()
		if onOrder != nil {
			onOrder(order)
		}
		if reply != nil {
			reply(w, r)
			return
		}
		g.answer(t, w, keys.platform, g.jump(fakeEpayGatewayJumpURL))
	}))
	t.Cleanup(server.Close)
	operation_setting.PayAddress = server.URL
	return g
}

func (g *fakeEpayGateway) jump(payURL string) map[string]string {
	return map[string]string{"code": "0", "msg": "success", "trade_no": "G1", "pay_type": "jump", "pay_info": payURL,
		"pid": matchaEpayTestMerchantID, "timestamp": strconv.FormatInt(time.Now().Unix(), 10)}
}

// answer writes fields as the gateway does: code as a number, signed with key
// unless it is nil.
func (g *fakeEpayGateway) answer(t *testing.T, w http.ResponseWriter, key *rsa.PrivateKey, fields map[string]string) {
	body := map[string]any{}
	for name, value := range fields {
		body[name] = value
	}
	if code, err := strconv.Atoi(fields["code"]); err == nil {
		body["code"] = code
	}
	if key != nil {
		body["sign"], body["sign_type"] = matchaEpaySign(t, key, fields), "RSA"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (g *fakeEpayGateway) last(t *testing.T) url.Values {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	require.NotEmpty(t, g.orders)
	return g.orders[len(g.orders)-1]
}

func captureEpayLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	oldWriter, oldError := gin.DefaultWriter, gin.DefaultErrorWriter
	gin.DefaultWriter, gin.DefaultErrorWriter = &out, &out
	t.Cleanup(func() { gin.DefaultWriter, gin.DefaultErrorWriter = oldWriter, oldError })
	return &out
}

type epayOrderFlow struct {
	name      string
	path      string
	body      string
	handler   gin.HandlerFunc
	money     string
	orderName string
	notify    string
	returnTo  string
	// status reads the stored order's status.
	status func(tradeNo string) string
	// closed is the status of an order the gateway refused.
	closed string
}

// epayOrderFlows are all places that start an Epay payment.
func epayOrderFlows(t *testing.T) ([]epayOrderFlow, matchaEpayRSATestKeys, *gorm.DB) {
	t.Helper()
	keys, db := setupTrialPackControllerTest(t)
	require.NoError(t, db.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}))
	trialCreateUser(t, db, 1, "default", 0)
	// Plans are cached by id across tests, so this one has its own.
	plan := &model.SubscriptionPlan{Id: 2027010201, Title: "Monthly", PriceAmount: 30, Currency: "CNY", DurationUnit: model.SubscriptionDurationMonth, DurationValue: 1, Enabled: true}
	require.NoError(t, db.Create(plan).Error)
	skip := operation_setting.GetPaymentSetting().EpaySkipCreateResponseVerify
	t.Cleanup(func() { operation_setting.GetPaymentSetting().EpaySkipCreateResponseVerify = skip })
	topUpStatus := func(tradeNo string) string {
		if topUp := model.GetTopUpByTradeNo(tradeNo); topUp != nil {
			return topUp.Status
		}
		return ""
	}
	return []epayOrderFlow{
		{"top-up", "/api/user/pay", `{"amount":10,"payment_method":"alipay"}`, RequestEpay, "70.00", "抹茶公益站赞助",
			"https://router.example.com/api/user/epay/notify", "https://router.example.com/usage-logs", topUpStatus, common.TopUpStatusFailed},
		{"subscription", "/api/subscription/epay/pay", fmt.Sprintf(`{"plan_id":%d,"payment_method":"alipay"}`, plan.Id), SubscriptionRequestEpay, "30.00", "SUB:Monthly",
			"https://router.example.com/api/subscription/epay/notify", "https://router.example.com/api/subscription/epay/return", func(tradeNo string) string {
				if order := model.GetSubscriptionOrderByTradeNo(tradeNo); order != nil {
					return order.Status
				}
				return ""
			}, common.TopUpStatusExpired},
		{"trial pack", "/api/user/trial-pack/pay", `{"payment_method":"alipay"}`, RequestTrialPackPay, "7.00", "抹茶公益站赞助（新人体验包）",
			"https://router.example.com/api/user/epay/notify", "https://router.example.com/usage-logs", topUpStatus, common.TopUpStatusFailed},
	}, keys, db
}

func (f epayOrderFlow) start(ctx context.Context, userAgent string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, f.path, strings.NewReader(f.body)).WithContext(ctx)
	c.Request.Host = "router.example.com"
	c.Request.RemoteAddr = "203.0.113.7:4711"
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("User-Agent", userAgent)
	c.Set("id", 1)
	f.handler(c)
	return w
}

type epayOrderAnswer struct {
	Message string            `json:"message"`
	URL     string            `json:"url"`
	Data    map[string]string `json:"data"`
}

func (f epayOrderFlow) succeed(t *testing.T, userAgent string) epayOrderAnswer {
	t.Helper()
	w := f.start(context.Background(), userAgent)
	require.Equal(t, http.StatusOK, w.Code)
	var answer epayOrderAnswer
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer), w.Body.String())
	require.Equal(t, "success", answer.Message, w.Body.String())
	return answer
}

func TestEpayRSAOrdersAreStoredThenCreatedByTheServer(t *testing.T) {
	flows, keys, _ := epayOrderFlows(t)
	gateway := startFakeEpayGateway(t, keys)
	logs := captureEpayLog(t)
	for _, flow := range flows {
		t.Run(flow.name, func(t *testing.T) {
			var statusAtGateway string
			gateway.onOrder = func(order url.Values) { statusAtGateway = flow.status(order.Get("out_trade_no")) }
			w := flow.start(context.Background(), "Mozilla/5.0")
			var answer map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer), w.Body.String())
			require.Equal(t, "success", answer["message"], w.Body.String())
			assert.Equal(t, fakeEpayGatewayJumpURL, answer["url"])
			assert.Equal(t, map[string]any{}, answer["data"], "an empty object, which the web console follows as a link")

			order := gateway.last(t)
			assert.Equal(t, common.TopUpStatusPending, statusAtGateway, "the order is stored before the gateway hears of it")
			assert.Equal(t, common.TopUpStatusPending, flow.status(order.Get("out_trade_no")))
			for name, want := range map[string]string{
				"pid": matchaEpayTestMerchantID, "type": "alipay", "method": "jump", "sign_type": "RSA", "clientip": "203.0.113.7",
				"money": flow.money, "name": flow.orderName, "notify_url": flow.notify, "return_url": flow.returnTo,
			} {
				assert.Equal(t, want, order.Get(name), name)
			}
			assert.NotContains(t, w.Body.String(), order.Get("sign"))
			assert.NotContains(t, logs.String(), order.Get("sign"))
		})
	}
}

// Merchant consoles show keys as one Base64 string without PEM lines; that is
// also how they are stored. Both forms must start orders and verify answers.
func TestEpayRSAOrdersAcceptBareAndPEMKeys(t *testing.T) {
	flows, keys, _ := epayOrderFlows(t)
	startFakeEpayGateway(t, keys)
	setting := operation_setting.GetPaymentSetting()
	require.NotContains(t, setting.EpayMerchantPrivateKey+setting.EpayPlatformPublicKey, "-----BEGIN")
	require.NotContains(t, setting.EpayMerchantPrivateKey+setting.EpayPlatformPublicKey, "\n")
	assert.Equal(t, fakeEpayGatewayJumpURL, flows[0].succeed(t, "Mozilla/5.0").URL, "bare Base64")

	pkcs8, err := x509.MarshalPKCS8PrivateKey(keys.merchant)
	require.NoError(t, err)
	pkix, err := x509.MarshalPKIXPublicKey(&keys.platform.PublicKey)
	require.NoError(t, err)
	for name, pair := range map[string][2]*pem.Block{
		"PKCS#8 and PKIX": {{Type: "PRIVATE KEY", Bytes: pkcs8}, {Type: "PUBLIC KEY", Bytes: pkix}},
		"PKCS#1":          {{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(keys.merchant)}, {Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&keys.platform.PublicKey)}},
	} {
		setting.EpayMerchantPrivateKey = string(pem.EncodeToMemory(pair[0]))
		setting.EpayPlatformPublicKey = string(pem.EncodeToMemory(pair[1]))
		assert.Equal(t, fakeEpayGatewayJumpURL, flows[0].succeed(t, "Mozilla/5.0").URL, name)
		require.NotNil(t, getEpayService(), "%s: callbacks accept the same keys", name)
	}
}

func TestEpayRSAOrderFailures(t *testing.T) {
	flows, keys, db := epayOrderFlows(t)
	gateway := startFakeEpayGateway(t, keys)
	logs := captureEpayLog(t)
	with := func(name, value string) map[string]string {
		fields := gateway.jump(fakeEpayGatewayJumpURL)
		fields[name] = value
		return fields
	}
	signed := func(fields map[string]string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) { gateway.answer(t, w, keys.platform, fields) }
	}
	unsigned := func(fields map[string]string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) { gateway.answer(t, w, nil, fields) }
	}
	const missing, invalid = "epay: response missing signature", "epay: invalid signature"
	cases := []struct {
		name  string
		reply func(http.ResponseWriter, *http.Request)
		// uncertain: the gateway may have accepted the order, so it stays pending.
		uncertain bool
		log       string
		// skipped: also refused when response verification is switched off.
		skipped bool
	}{
		{"no answer in time", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, true, "outcome uncertain", true},
		{"connection lost", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true, "outcome uncertain", true},
		{"cut off answer", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, `{"code":0`)
		}, true, "outcome uncertain", true},
		{"HTTP error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, false, "HTTP 502", true},
		{"not JSON", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>busy</html>") }, false, "decode response", true},
		{"refused by the gateway", signed(map[string]string{"code": "-1", "msg": "channel closed"}), false, "code -1: channel closed", true},
		{"refusal repeating the order", func(w http.ResponseWriter, r *http.Request) {
			gateway.answer(t, w, keys.platform, map[string]string{"code": "-1", "msg": "bad order " + r.PostForm.Encode()})
		}, false, "code -1: bad order", true},
		{"no signature", unsigned(gateway.jump(fakeEpayGatewayJumpURL)), false, missing, false},
		{"signed with another key", func(w http.ResponseWriter, _ *http.Request) {
			gateway.answer(t, w, keys.merchant, gateway.jump(fakeEpayGatewayJumpURL))
		}, false, invalid, false},
		{"another merchant", signed(with("pid", "9999")), false, "partner id mismatch", true},
		{"not a link", signed(with("pay_type", "qrcode")), false, "unsupported pay_type", true},
		{"script link", signed(with("pay_info", "javascript:alert(1)")), false, "invalid payment URL", true},
		{"app link", signed(with("pay_info", "weixin://wxpay/bizpayurl?pr=x")), false, "invalid payment URL", true},
		{"no link", signed(with("pay_info", "")), false, "invalid payment URL", true},
	}
	for _, skip := range []bool{false, true} {
		for _, tc := range cases {
			if skip && !tc.skipped {
				continue
			}
			for _, flow := range flows {
				t.Run(fmt.Sprintf("%s/%s/skip=%v", tc.name, flow.name, skip), func(t *testing.T) {
					// Orders left pending count towards the account's daily trial packs.
					require.NoError(t, db.Where("user_id = ?", 1).Delete(&model.MatchaTrialPackOrder{}).Error)
					operation_setting.GetPaymentSetting().EpaySkipCreateResponseVerify = skip
					gateway.reply = tc.reply
					logs.Reset()
					ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
					defer cancel()
					w := flow.start(ctx, "Mozilla/5.0")
					body := w.Body.String()
					assert.Equal(t, http.StatusOK, w.Code)
					assert.Contains(t, body, "Failed to start payment")
					assert.NotContains(t, body, `"url"`)
					assert.NotContains(t, body, "epay:", "the reason is for the log only")
					assert.NotContains(t, body, "channel closed")

					order := gateway.last(t)
					want := flow.closed
					if tc.uncertain {
						want = common.TopUpStatusPending
					}
					assert.Equal(t, want, flow.status(order.Get("out_trade_no")))

					text := logs.String()
					assert.Contains(t, text, tc.log)
					assert.Equal(t, tc.log == missing, strings.Contains(text, missing), "a missing signature is told apart from a wrong one")
					assert.NotContains(t, text, order.Get("sign"))
					assert.NotContains(t, text, url.QueryEscape(order.Get("sign")))
					assert.NotContains(t, text, fakeEpayGatewayJumpURL, "no complete response in the log")
					assert.NotContains(t, text, operation_setting.GetPaymentSetting().EpayMerchantPrivateKey)
				})
			}
		}
	}
}

// The switch skips only the signature of the create response.
func TestEpayRSASkipSwitchReachesEveryOrderFlow(t *testing.T) {
	flows, keys, _ := epayOrderFlows(t)
	gateway := startFakeEpayGateway(t, keys)
	require.False(t, operation_setting.GetPaymentSetting().EpaySkipCreateResponseVerify, "off by default")
	operation_setting.GetPaymentSetting().EpaySkipCreateResponseVerify = true
	gateway.reply = func(w http.ResponseWriter, _ *http.Request) {
		gateway.answer(t, w, nil, gateway.jump(fakeEpayGatewayJumpURL))
	}
	for _, flow := range flows {
		answer := flow.succeed(t, "Mozilla/5.0")
		assert.Equal(t, fakeEpayGatewayJumpURL, answer.URL, flow.name)
		assert.Empty(t, answer.Data, flow.name)
	}
	// Callbacks are still verified.
	topUp := gateway.orders[0]
	assert.Equal(t, "fail", trialCallback(t, keys.merchant, topUp.Get("out_trade_no"), topUp.Get("money")))
	assert.Equal(t, common.TopUpStatusPending, flows[0].status(topUp.Get("out_trade_no")))
	assert.Equal(t, "success", trialCallback(t, keys.platform, topUp.Get("out_trade_no"), topUp.Get("money")))
}

// A gateway may answer with plain http links. Upstream follows them, and so
// does the fork: the answer carries the gateway's signature.
func TestEpayRSAOrderAcceptsPlainHTTPPaymentLink(t *testing.T) {
	flows, keys, _ := epayOrderFlows(t)
	gateway := startFakeEpayGateway(t, keys)
	const plain = "http://cashier.example.com/pay/1"
	gateway.reply = func(w http.ResponseWriter, _ *http.Request) {
		gateway.answer(t, w, keys.platform, gateway.jump(plain))
	}
	assert.Equal(t, plain, flows[0].succeed(t, "Mozilla/5.0").URL)
	app := flows[0].succeed(t, "MatchaTearoom/1.0")
	assert.Equal(t, "https://router.example.com/api/user/epay/relay", app.URL, "the apps insist on https")
	assert.Equal(t, plain, app.Data["pay_url"])
}

func TestEpayStartErrorTextDropsOpaqueValuesAndIsBounded(t *testing.T) {
	signature := strings.Repeat("aB3+/", 68) + "aB=="
	text := epayStartErrorText(fmt.Errorf("epay: request failed with code -1: bad sign=%s for pid=1001&sign=%s", signature, url.QueryEscape(signature)))
	assert.Equal(t, "epay: request failed with code -1: bad [...] for pid=1001&[...]", text)
	assert.LessOrEqual(t, len([]rune(epayStartErrorText(fmt.Errorf("epay: %s", strings.Repeat("签名 ", 5000))))), 303)
	assert.Equal(t, "epay: invalid signature", epayStartErrorText(fmt.Errorf("epay: invalid signature")))
}

// clientip comes from the trusted proxy chain, not from what the buyer claims.
func TestEpayRSAOrderSendsTheRealClientAddress(t *testing.T) {
	flows, keys, _ := epayOrderFlows(t)
	gateway := startFakeEpayGateway(t, keys)
	trusted, _, err := common.ResolveTrustedProxies("")
	require.NoError(t, err)
	for _, flow := range flows {
		engine := gin.New()
		require.NoError(t, common.ConfigureTrustedProxies(engine, trusted))
		engine.POST(flow.path, func(c *gin.Context) { c.Set("id", 1) }, flow.handler)
		for _, tc := range []struct{ remote, forwarded, want string }{
			{"172.20.0.2:1", "198.51.100.1, 203.0.113.9", "203.0.113.9"}, // the first entry was sent by the buyer
			{"203.0.113.10:1", "198.51.100.1", "203.0.113.10"},           // not behind a proxy: headers are ignored
		} {
			req := httptest.NewRequest(http.MethodPost, flow.path, strings.NewReader(flow.body))
			req.RemoteAddr = tc.remote
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, req)
			require.Contains(t, w.Body.String(), `"success"`, flow.name)
			assert.Equal(t, tc.want, gateway.last(t).Get("clientip"), flow.name)
		}
	}
}
