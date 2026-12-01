package router

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fork-only: an image model called through a chat-style endpoint gets a 400
// from the site itself, decided from the endpoint types the site derives from
// its own channels (the same data /api/pricing publishes). The upstream is
// never called, nothing is billed and the channel stays as it was.
func TestImageModelOnChatEndpointsAnswers400BeforeAnyChannel(t *testing.T) {
	const imageModel = "gpt-image-1"
	harness := newRelayHarness(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Model{}, &model.Vendor{}))
	channel := harness.newChannel(constant.ChannelTypeOpenAI, "sk-upstream")
	channel.Models = imageModel + "," + relayTestModel
	channel = harness.install(t, channel)
	model.RefreshPricing()
	t.Cleanup(model.InvalidatePricingCache)

	require.Equal(t, []constant.EndpointType{constant.EndpointTypeImageGeneration, constant.EndpointTypeOpenAI},
		model.GetModelSupportEndpointTypes(imageModel), "endpoint types as the live site reports them for gpt-image")
	require.True(t, middleware.IsImageOnlyModel(imageModel))
	require.False(t, middleware.IsImageOnlyModel(relayTestModel))

	imageChat := `{"model":"` + imageModel + `","messages":[{"role":"user","content":"draw a cat"}]}`
	for name, tc := range map[string]struct{ path, body string }{
		"chat completions":        {"/v1/chat/completions", imageChat},
		"chat completions stream": {"/v1/chat/completions", strings.Replace(imageChat, `"messages"`, `"stream":true,"messages"`, 1)},
		"legacy completions":      {"/v1/completions", `{"model":"` + imageModel + `","prompt":"draw a cat"}`},
		"responses":               {"/v1/responses", `{"model":"` + imageModel + `","input":"draw a cat"}`},
		"messages":                {"/v1/messages", `{"model":"` + imageModel + `","max_tokens":16,"messages":[{"role":"user","content":"draw a cat"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			harness.upstream.reset()
			var userBefore model.User
			require.NoError(t, model.DB.First(&userBefore, harness.userID).Error)

			outcome := harness.post(t, tc.path, tc.body)

			require.Equal(t, http.StatusBadRequest, outcome.status, outcome.body)
			var payload struct {
				Type  string `json:"type"`
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
					Param   string `json:"param"`
					Code    string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, common.Unmarshal([]byte(outcome.body), &payload))
			assert.Equal(t, "invalid_request_error", payload.Error.Type)
			assert.Equal(t, middleware.ErrorCodeImageModelRequiresImagesEndpoint, payload.Error.Code)
			assert.Contains(t, payload.Error.Message, "/v1/images/generations")
			assert.Contains(t, payload.Error.Message, "/v1/images/edits")
			if tc.path == "/v1/messages" {
				assert.Equal(t, "error", payload.Type)
			}

			assert.Empty(t, harness.upstream.captured(), "no request reaches the upstream, so there is nothing to retry")
			assert.Zero(t, outcome.quota, "the token is not charged")
			assert.Zero(t, outcome.log.Id, "no consume log")
			var userAfter model.User
			require.NoError(t, model.DB.First(&userAfter, harness.userID).Error)
			assert.Equal(t, userBefore.Quota, userAfter.Quota, "the wallet is not charged")
			assert.Equal(t, userBefore.UsedQuota, userAfter.UsedQuota)
			var stored model.Channel
			require.NoError(t, model.DB.First(&stored, channel.Id).Error)
			assert.Equal(t, common.ChannelStatusEnabled, stored.Status, "the channel is not disabled")
		})
	}

	t.Run("an ordinary chat model on the same channel still reaches the upstream", func(t *testing.T) {
		harness.upstream.reset()
		outcome := harness.post(t, "/v1/chat/completions", relayTestBody)
		require.Equal(t, http.StatusOK, outcome.status, outcome.body)
		require.Len(t, harness.upstream.captured(), 1)
		assert.Contains(t, harness.upstream.captured()[0].URL, "/v1/chat/completions")
		assert.NotContains(t, outcome.body, middleware.ErrorCodeImageModelRequiresImagesEndpoint)
	})

	t.Run("the image model still reaches the upstream on the Images API", func(t *testing.T) {
		harness.upstream.reset()
		harness.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"created":1730000000,"data":[{"b64_json":"aGVsbG8="}],"usage":{"input_tokens":10,"output_tokens":100,"total_tokens":110}}`)
		}
		t.Cleanup(func() {
			harness.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) { writeChat(w, request) }
		})
		outcome := harness.post(t, "/v1/images/generations", `{"model":"`+imageModel+`","prompt":"a cat","n":1,"size":"1024x1024"}`)
		require.Equal(t, http.StatusOK, outcome.status, outcome.body)
		require.Len(t, harness.upstream.captured(), 1)
		assert.Contains(t, harness.upstream.captured()[0].URL, "/v1/images/generations")
		assert.NotContains(t, outcome.body, middleware.ErrorCodeImageModelRequiresImagesEndpoint)
	})
}

// A model the site serves on a chat-capable channel as well as for images
// (here a gpt-image name on a channel that also advertises Responses and
// Anthropic, like a relayed New API) keeps the old behaviour.
func TestImageModelOnChatCapableChannelIsNotBlocked(t *testing.T) {
	const imageModel = "gpt-image-1"
	harness := newRelayHarness(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Model{}, &model.Vendor{}))
	channel := harness.newChannel(constant.ChannelTypeNewAPI, "sk-upstream")
	channel.Models = imageModel
	harness.install(t, channel)
	model.RefreshPricing()
	t.Cleanup(model.InvalidatePricingCache)

	require.Contains(t, model.GetModelSupportEndpointTypes(imageModel), constant.EndpointTypeOpenAIResponse)
	require.False(t, middleware.IsImageOnlyModel(imageModel))

	outcome := harness.post(t, "/v1/chat/completions", `{"model":"`+imageModel+`","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	assert.NotEqual(t, http.StatusBadRequest, outcome.status, outcome.body)
	assert.Len(t, harness.upstream.captured(), 1, "forwarded as before")
}
