package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// watchedBody records whether anything read the request body.
type watchedBody struct {
	reader io.Reader
	read   atomic.Bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.read.Store(true)
	return b.reader.Read(p)
}

func (b *watchedBody) Close() error { return nil }

type gateHarness struct {
	*relayHarness
	engine *gin.Engine
}

// newGateHarness serves the relay routes in-process so a test can see whether
// the request body was touched.
func newGateHarness(t *testing.T) *gateHarness {
	t.Helper()
	harness := newRelayHarness(t)
	harness.install(t, harness.newChannel(constant.ChannelTypeOpenAI, "sk-upstream"))
	engine := gin.New()
	SetRelayRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	SetVideoRouter(engine)
	SetTaskRouter(engine)
	return &gateHarness{relayHarness: harness, engine: engine}
}

func (h *gateHarness) setUser(t *testing.T, quota int, billingPreference string) {
	t.Helper()
	setting := ""
	if billingPreference != "" {
		setting = `{"billing_preference":"` + billingPreference + `"}`
	}
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).
		Updates(map[string]any{"quota": quota, "setting": setting}).Error)
}

func (h *gateHarness) addActiveSubscription(t *testing.T) {
	t.Helper()
	require.NoError(t, model.DB.Create(&model.UserSubscription{
		UserId: h.userID, PlanId: 1, AmountTotal: 1_000_000, Status: "active",
		StartTime: time.Now().Add(-time.Hour).Unix(), EndTime: time.Now().Add(time.Hour).Unix(),
	}).Error)
	t.Cleanup(func() { model.DB.Where("user_id = ?", h.userID).Delete(&model.UserSubscription{}) })
}

func setOptionForTest(t *testing.T, key, value, restore string) {
	t.Helper()
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{key: value}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{key: restore})) })
}

type gateRequest struct {
	method, path, contentType, body string
	websocket                       bool
}

func (h *gateHarness) serve(t *testing.T, request gateRequest) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	body := &watchedBody{reader: strings.NewReader(request.body)}
	httpRequest := httptest.NewRequest(request.method, request.path, body)
	httpRequest.Header.Set("Authorization", "Bearer "+relayTestToken)
	if request.contentType != "" {
		httpRequest.Header.Set("Content-Type", request.contentType)
	}
	if request.websocket {
		httpRequest.Header.Set("Connection", "Upgrade")
		httpRequest.Header.Set("Upgrade", "websocket")
		httpRequest.Header.Set("Sec-WebSocket-Version", "13")
		httpRequest.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	}
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, httpRequest)
	h.waitIdle(t)
	return recorder, body.read.Load()
}

func multipartBody(field string) (string, string) {
	const boundary = "gateboundary"
	body := "--" + boundary + "\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\n" + relayTestModel + "\r\n" +
		"--" + boundary + "\r\nContent-Disposition: form-data; name=\"" + field + "\"; filename=\"a.png\"\r\nContent-Type: image/png\r\n\r\n" +
		strings.Repeat("x", 1024) + "\r\n--" + boundary + "--\r\n"
	return "multipart/form-data; boundary=" + boundary, body
}

func withoutRequestID(message string) string {
	if index := strings.Index(message, " (request id:"); index >= 0 {
		return message[:index]
	}
	return message
}

// Fork-only: an account with no wallet balance and no active subscription is
// refused with billing's own "insufficient quota" answer before anything reads
// the request body, on every model entry point.
func TestUnfundedAccountIsRefusedBeforeTheBodyIsRead(t *testing.T) {
	harness := newGateHarness(t)
	harness.setUser(t, 0, "")
	big := `{"model":"` + relayTestModel + `","messages":[{"role":"user","content":"` + strings.Repeat("a", 1<<20) + `"}]}`
	formType, imageForm := multipartBody("image")
	_, audioForm := multipartBody("file")

	// Ordered so the WebSocket upgrades, which panic on a ResponseRecorder once
	// they get past the check, run last.
	for _, tc := range []struct {
		name    string
		request gateRequest
	}{
		{"chat completions", gateRequest{method: http.MethodPost, path: "/v1/chat/completions", contentType: "application/json", body: big}},
		{"completions", gateRequest{method: http.MethodPost, path: "/v1/completions", contentType: "application/json", body: big}},
		{"responses", gateRequest{method: http.MethodPost, path: "/v1/responses", contentType: "application/json", body: big}},
		{"responses compact", gateRequest{method: http.MethodPost, path: "/v1/responses/compact", contentType: "application/json", body: big}},
		{"messages", gateRequest{method: http.MethodPost, path: "/v1/messages", contentType: "application/json", body: big}},
		{"gemini native", gateRequest{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent", contentType: "application/json", body: big}},
		{"gemini on /v1", gateRequest{method: http.MethodPost, path: "/v1/models/gemini-2.5-flash:generateContent", contentType: "application/json", body: big}},
		{"image generations", gateRequest{method: http.MethodPost, path: "/v1/images/generations", contentType: "application/json", body: big}},
		{"image edits form", gateRequest{method: http.MethodPost, path: "/v1/images/edits", contentType: formType, body: imageForm}},
		{"audio transcription", gateRequest{method: http.MethodPost, path: "/v1/audio/transcriptions", contentType: formType, body: audioForm}},
		{"audio speech", gateRequest{method: http.MethodPost, path: "/v1/audio/speech", contentType: "application/json", body: big}},
		{"embeddings", gateRequest{method: http.MethodPost, path: "/v1/embeddings", contentType: "application/json", body: big}},
		{"rerank", gateRequest{method: http.MethodPost, path: "/v1/rerank", contentType: "application/json", body: big}},
		{"video generations", gateRequest{method: http.MethodPost, path: "/v1/video/generations", contentType: "application/json", body: big}},
		{"responses websocket", gateRequest{method: http.MethodGet, path: "/v1/responses", websocket: true}},
	} {
		request := tc.request
		t.Run(tc.name, func(t *testing.T) {
			harness.upstream.reset()
			recorder, bodyRead := harness.serve(t, request)

			assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
			assert.False(t, bodyRead, "the request body must not be read")
			reply := gjson.Parse(recorder.Body.String())
			code, message := reply.Get("error.code").String(), reply.Get("error.message").String()
			switch {
			case request.path == "/v1/messages":
				assert.Equal(t, "error", reply.Get("type").String())
			case strings.HasPrefix(request.path, "/v1/video/"):
				code, message = reply.Get("code").String(), reply.Get("message").String()
			}
			if request.path != "/v1/messages" {
				assert.Equal(t, "insufficient_user_quota", code)
			}
			assert.Contains(t, message, "request id:")
			assert.Empty(t, harness.upstream.captured())
		})
	}

	t.Run("listing models still works", func(t *testing.T) {
		recorder, _ := harness.serve(t, gateRequest{method: http.MethodGet, path: "/v1/models"})
		assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	})
}

// The early answer is the one billing gives after reading the body: same
// status, same error code, same text, for each billing preference.
func TestUnfundedAccountGetsTheSameAnswerAsBilling(t *testing.T) {
	harness := newGateHarness(t)
	chat := gateRequest{method: http.MethodPost, path: "/v1/chat/completions", contentType: "application/json", body: relayTestBody}
	messages := gateRequest{method: http.MethodPost, path: "/v1/messages", contentType: "application/json",
		body: `{"model":"` + relayTestModel + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`}

	for _, preference := range []string{"", "subscription_first", "wallet_only", "wallet_first", "subscription_only"} {
		for name, request := range map[string]gateRequest{"chat": chat, "messages": messages} {
			t.Run(preference+"/"+name, func(t *testing.T) {
				harness.setUser(t, 0, preference)

				early, earlyRead := harness.serve(t, request)
				setOptionForTest(t, "matcha_funding_precheck.enabled", "false", "true")
				billed, billedRead := harness.serve(t, request)

				require.False(t, earlyRead)
				require.True(t, billedRead, "with the check off the request reaches billing")
				assert.Equal(t, billed.Code, early.Code)
				for _, field := range []string{"type", "error.type", "error.code", "error.param"} {
					assert.Equal(t, gjson.Get(billed.Body.String(), field).String(), gjson.Get(early.Body.String(), field).String(), field)
				}
				assert.Equal(t, withoutRequestID(gjson.Get(billed.Body.String(), "error.message").String()),
					withoutRequestID(gjson.Get(early.Body.String(), "error.message").String()))
				assert.Empty(t, harness.upstream.captured())
			})
		}
	}
}

// Accounts that billing may let through are not stopped here.
func TestFundedOrUnknownAccountsReachBilling(t *testing.T) {
	harness := newGateHarness(t)
	chat := gateRequest{method: http.MethodPost, path: "/v1/chat/completions", contentType: "application/json", body: relayTestBody}

	t.Run("wallet balance", func(t *testing.T) {
		harness.setUser(t, 1_000_000, "")
		recorder, bodyRead := harness.serve(t, chat)
		assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.True(t, bodyRead)
	})
	for _, preference := range []string{"", "wallet_first", "subscription_only"} {
		t.Run("active subscription/"+preference, func(t *testing.T) {
			harness.setUser(t, 0, preference)
			harness.addActiveSubscription(t)
			_, bodyRead := harness.serve(t, chat)
			assert.True(t, bodyRead, "a subscriber goes on to billing")
		})
	}
	t.Run("wallet_only ignores the subscription", func(t *testing.T) {
		harness.setUser(t, 0, "wallet_only")
		harness.addActiveSubscription(t)
		recorder, bodyRead := harness.serve(t, chat)
		assert.Equal(t, http.StatusForbidden, recorder.Code)
		assert.False(t, bodyRead)
	})
	t.Run("free models skip pre-consume", func(t *testing.T) {
		harness.setUser(t, 0, "")
		setOptionForTest(t, "quota_setting.enable_free_model_pre_consume", "false", "true")
		_, bodyRead := harness.serve(t, chat)
		assert.True(t, bodyRead, "a price-0 model may be callable without funds, so the check stands aside")
	})
	t.Run("Midjourney keeps its own check", func(t *testing.T) {
		// Midjourney compares the wallet with a per-call price and lets some
		// actions through without one; Realtime (GET upgrade, not testable on
		// a recorder) is exempt for the same reason.
		harness.setUser(t, 0, "")
		_, bodyRead := harness.serve(t, gateRequest{method: http.MethodPost, path: "/mj/submit/imagine", contentType: "application/json", body: `{"prompt":"a cat"}`})
		assert.True(t, bodyRead)

		// A model name containing "/mj/" does not make a Gemini path one.
		recorder, bodyRead := harness.serve(t, gateRequest{method: http.MethodPost, path: "/v1beta/models/x/mj/task/y:generateContent", contentType: "application/json", body: `{}`})
		assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
		assert.False(t, bodyRead)
	})
	t.Run("switched off", func(t *testing.T) {
		harness.setUser(t, 0, "")
		setOptionForTest(t, "matcha_funding_precheck.enabled", "false", "true")
		_, bodyRead := harness.serve(t, chat)
		assert.True(t, bodyRead)
	})
	t.Run("negative balance", func(t *testing.T) {
		harness.setUser(t, -5, "")
		recorder, bodyRead := harness.serve(t, chat)
		assert.Equal(t, http.StatusForbidden, recorder.Code)
		assert.False(t, bodyRead)
	})
}
