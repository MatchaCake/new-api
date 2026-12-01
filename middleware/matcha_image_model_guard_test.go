package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The endpoint types below are what model.GetModelSupportEndpointTypes returns
// on the live site (see /api/pricing) for each kind of model.
var imageGuardTestEndpoints = map[string][]constant.EndpointType{
	// gpt-image on an OpenAI-type channel (cpa-openai)
	"openai/gpt-image-2.6": {constant.EndpointTypeImageGeneration, constant.EndpointTypeOpenAI},
	"openai/gpt-image-1.5": {constant.EndpointTypeImageGeneration, constant.EndpointTypeOpenAI},
	// ordinary chat models
	"openai/gpt-6-luna":          {constant.EndpointTypeOpenAI},
	"anthropic/claude-haiku-5-5": {constant.EndpointTypeAnthropic, constant.EndpointTypeOpenAI},
	// chat models that also draw: Gemini channel, and a chat model whose
	// metadata adds the Images API
	"gemini-3-pro-image":       {constant.EndpointTypeGemini, constant.EndpointTypeOpenAI},
	"gemini-2.5-flash-image":   {constant.EndpointTypeOpenAI, constant.EndpointTypeImageGeneration},
	"imagen-4.0-generate":      {constant.EndpointTypeImageGeneration, constant.EndpointTypeGemini, constant.EndpointTypeOpenAI},
	"relayed/gpt-image-2.6":    {constant.EndpointTypeImageGeneration, constant.EndpointTypeOpenAI, constant.EndpointTypeOpenAIResponse, constant.EndpointTypeAnthropic},
	"gpt-image-on-responses-1": {constant.EndpointTypeImageGeneration, constant.EndpointTypeOpenAIResponse},
	// an image-looking name the site knows nothing about: "gpt-image-unknown"
}

func withImageGuardTestEndpoints(t *testing.T) {
	t.Helper()
	original := imageGuardEndpointTypes
	imageGuardEndpointTypes = func(modelName string) []constant.EndpointType {
		return imageGuardTestEndpoints[modelName]
	}
	t.Cleanup(func() { imageGuardEndpointTypes = original })
}

func TestIsImageOnlyModel(t *testing.T) {
	withImageGuardTestEndpoints(t)

	blocked := []string{"openai/gpt-image-2.6", "openai/gpt-image-1.5"}
	for _, name := range blocked {
		assert.True(t, IsImageOnlyModel(name), name)
	}
	allowed := []string{
		"", "openai/gpt-6-luna", "anthropic/claude-haiku-5-5",
		"gemini-3-pro-image", "gemini-2.5-flash-image", "imagen-4.0-generate",
		"relayed/gpt-image-2.6", "gpt-image-on-responses-1", "gpt-image-unknown",
	}
	for _, name := range allowed {
		assert.False(t, IsImageOnlyModel(name), name)
	}
}

type imageGuardResult struct {
	code       int
	nextCalled bool
	body       map[string]any
}

func serveImageGuard(t *testing.T, method, path, contentType, body string) imageGuardResult {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	nextCalled := false
	engine.Use(func(c *gin.Context) {
		c.Set(common.RequestIdKey, "test-request-id")
		c.Next()
	})
	engine.Any("/*path", ImageModelChatGuard(), func(c *gin.Context) {
		nextCalled = true
		// The body must still be readable after the guard looked at it.
		storage, err := common.GetBodyStorage(c)
		require.NoError(t, err)
		raw, err := storage.Bytes()
		require.NoError(t, err)
		require.Equal(t, body, string(raw))
		c.Status(http.StatusNoContent)
	})
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	engine.ServeHTTP(recorder, request)
	result := imageGuardResult{code: recorder.Code, nextCalled: nextCalled}
	if recorder.Code == http.StatusBadRequest {
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result.body))
	}
	return result
}

func TestImageModelChatGuardRejectsImageModelsOnChatEndpoints(t *testing.T) {
	withImageGuardTestEndpoints(t)

	for _, path := range []string{"/v1/chat/completions", "/v1/completions", "/v1/responses", "/v1/responses/compact", "/v1/messages", "/pg/chat/completions"} {
		t.Run(path, func(t *testing.T) {
			result := serveImageGuard(t, http.MethodPost, path, "application/json; charset=utf-8",
				`{"model":"openai/gpt-image-2.6","messages":[{"role":"user","content":"draw a cat"}],"stream":true}`)

			require.Equal(t, http.StatusBadRequest, result.code)
			assert.False(t, result.nextCalled, "the request must not reach channel selection")
			errBody, ok := result.body["error"].(map[string]any)
			require.True(t, ok, "OpenAI-style error object")
			assert.Equal(t, "invalid_request_error", errBody["type"])
			assert.Equal(t, ErrorCodeImageModelRequiresImagesEndpoint, errBody["code"])
			assert.Equal(t, "model", errBody["param"])
			message, _ := errBody["message"].(string)
			assert.Contains(t, message, "openai/gpt-image-2.6 是画图模型")
			assert.Contains(t, message, "is an image model")
			assert.Contains(t, message, "/v1/images/generations")
			assert.Contains(t, message, "/v1/images/edits")
			assert.Contains(t, message, "test-request-id")
			if path == "/v1/messages" {
				assert.Equal(t, "error", result.body["type"], "Anthropic clients need a top-level type")
			} else {
				assert.NotContains(t, result.body, "type")
			}
		})
	}
}

func TestImageModelChatGuardLetsOtherRequestsThrough(t *testing.T) {
	withImageGuardTestEndpoints(t)

	tests := []struct {
		name, method, path, contentType, body string
	}{
		{"ordinary chat model", http.MethodPost, "/v1/chat/completions", "application/json", `{"model":"openai/gpt-6-luna","messages":[]}`},
		{"claude on messages", http.MethodPost, "/v1/messages", "application/json", `{"model":"anthropic/claude-haiku-5-5","messages":[]}`},
		{"gemini model that also draws", http.MethodPost, "/v1/chat/completions", "application/json", `{"model":"gemini-3-pro-image","messages":[]}`},
		{"chat model whose metadata adds images", http.MethodPost, "/v1/chat/completions", "application/json", `{"model":"gemini-2.5-flash-image","messages":[]}`},
		{"image model on a channel that also chats", http.MethodPost, "/v1/chat/completions", "application/json", `{"model":"relayed/gpt-image-2.6","messages":[]}`},
		{"image model the site has no endpoint data for", http.MethodPost, "/v1/chat/completions", "application/json", `{"model":"gpt-image-unknown","messages":[]}`},
		{"image model on images generations", http.MethodPost, "/v1/images/generations", "application/json", `{"model":"openai/gpt-image-2.6","prompt":"a cat"}`},
		{"image model on images edits", http.MethodPost, "/v1/images/edits", "application/json", `{"model":"openai/gpt-image-2.6","prompt":"a cat"}`},
		{"image model on legacy edits", http.MethodPost, "/v1/edits", "application/json", `{"model":"openai/gpt-image-2.6","prompt":"a cat"}`},
		{"multipart images edit", http.MethodPost, "/v1/images/edits", "multipart/form-data; boundary=x", "--x--\r\n"},
		{"non-JSON chat body", http.MethodPost, "/v1/chat/completions", "text/plain", `{"model":"openai/gpt-image-2.6"}`},
		{"invalid JSON is left to Distribute", http.MethodPost, "/v1/chat/completions", "application/json", `{"model":`},
		{"model that is not a string", http.MethodPost, "/v1/chat/completions", "application/json", `{"model":["openai/gpt-image-2.6"]}`},
		{"no model", http.MethodPost, "/v1/chat/completions", "application/json", `{"messages":[]}`},
		{"GET on a chat path", http.MethodGet, "/v1/responses", "", ``},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := serveImageGuard(t, test.method, test.path, test.contentType, test.body)
			assert.Equal(t, http.StatusNoContent, result.code)
			assert.True(t, result.nextCalled)
		})
	}
}
