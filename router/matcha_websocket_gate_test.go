package router

import (
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/stretchr/testify/assert"
	"github.com/tidwall/gjson"
)

// Upstream tests in this package exercise the WebSocket entries; the package
// runs with them open and the test below closes them itself.
func init() {
	if err := config.GlobalConfig.LoadFromDB(map[string]string{"matcha_websocket.enabled": "true"}); err != nil {
		panic(err)
	}
}

// Fork-only: with matcha_websocket.enabled off (the default), the WebSocket
// entries are refused before authentication; the HTTP Responses route and the
// rest of the API are untouched.
func TestWebSocketEntriesAreClosedByDefault(t *testing.T) {
	harness := newGateHarness(t)
	setOptionForTest(t, "matcha_websocket.enabled", "false", "true")

	for name, request := range map[string]gateRequest{
		"responses websocket": {method: http.MethodGet, path: "/v1/responses", websocket: true},
		"realtime websocket":  {method: http.MethodGet, path: "/v1/realtime?model=" + relayTestModel, websocket: true},
	} {
		t.Run(name, func(t *testing.T) {
			recorder, _ := harness.serve(t, request)
			assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
			assert.Equal(t, middleware.ErrorCodeWebSocketDisabled, gjson.Get(recorder.Body.String(), "error.code").String())
		})
	}

	t.Run("HTTP Responses still works", func(t *testing.T) {
		recorder, _ := harness.serve(t, gateRequest{method: http.MethodPost, path: "/v1/responses", contentType: "application/json",
			body: `{"model":"` + relayTestModel + `","input":"hi"}`})
		assert.NotEqual(t, middleware.ErrorCodeWebSocketDisabled, gjson.Get(recorder.Body.String(), "error.code").String())
	})
}
