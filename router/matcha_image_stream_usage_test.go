package router

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	streamImageModel = "gpt-image-1"
	partialEvent     = "data: {\"type\":\"image_generation.partial_image\",\"b64_json\":\"cGFydA==\",\"partial_image_index\":0}\n\n"
	completedEvent   = "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\"}\n\n"
)

func imageBody(stream bool, n int) string {
	body := `{"model":"` + streamImageModel + `","prompt":"a cat","size":"1024x1024","n":` + string(rune('0'+n))
	if stream {
		body += `,"stream":true`
	}
	return body + "}"
}

func lastConsumeLog(t *testing.T) model.Log {
	t.Helper()
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id DESC").First(&log).Error)
	return log
}

// Fork-only: a streamed, token-billed image request whose stream carried no
// usage is billed at the model's typical usage taken from the site's own
// non-stream logs (90th percentile completion, average prompt, never below the
// per-image floor or the request's own estimate), not at one token; requests
// with usage are billed as before.
func TestStreamedImageWithoutUsageIsBilledAtTheTypicalUsage(t *testing.T) {
	harness := newRelayHarness(t)
	channel := harness.newChannel(constant.ChannelTypeOpenAI, "sk-upstream")
	channel.Models = streamImageModel
	harness.install(t, channel)
	t.Cleanup(func() {
		harness.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) { writeChat(w, request) }
	})
	stream := func(events string) func(http.ResponseWriter, int, capturedRequest) {
		return func(w http.ResponseWriter, _ int, _ capturedRequest) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, events)
		}
	}
	// Five earlier non-stream requests of the model: prompt 100..500 (avg
	// 300), completion 1000..3000 (90th percentile 3000). A stream log and
	// another model's log are not samples.
	for i := 1; i <= 5; i++ {
		require.NoError(t, model.LOG_DB.Create(&model.Log{Type: model.LogTypeConsume, ModelName: streamImageModel,
			PromptTokens: 100 * i, CompletionTokens: 500 * (i + 1)}).Error)
	}
	require.NoError(t, model.LOG_DB.Create(&model.Log{Type: model.LogTypeConsume, ModelName: streamImageModel, IsStream: true, PromptTokens: 1, CompletionTokens: 90000}).Error)
	require.NoError(t, model.LOG_DB.Create(&model.Log{Type: model.LogTypeConsume, ModelName: relayTestModel, PromptTokens: 1, CompletionTokens: 90000}).Error)

	t.Run("the stream ends without usage", func(t *testing.T) {
		harness.upstream.respond = stream(partialEvent + completedEvent)
		outcome := harness.post(t, "/v1/images/generations", imageBody(true, 1))
		require.Equal(t, http.StatusOK, outcome.status, outcome.body)
		assert.Equal(t, 300, outcome.log.PromptTokens)
		assert.Equal(t, 3000, outcome.log.CompletionTokens)
		assert.Contains(t, outcome.log.Content, relay.MatchaEstimatedImageUsageNote)
		assert.Greater(t, outcome.quota, 1000)
	})

	t.Run("completion scales with the billed image count", func(t *testing.T) {
		harness.upstream.respond = stream(partialEvent + completedEvent + completedEvent)
		outcome := harness.post(t, "/v1/images/generations", imageBody(true, 2))
		require.Equal(t, http.StatusOK, outcome.status, outcome.body)
		assert.Equal(t, 6000, outcome.log.CompletionTokens)
	})

	t.Run("the upstream stream fails", func(t *testing.T) {
		harness.upstream.respond = stream(partialEvent + "data: {\"type\":\"error\",\"error\":{\"message\":\"upstream broke\"}}\n\n")
		outcome := harness.post(t, "/v1/images/generations", imageBody(true, 1))
		assert.Equal(t, 3000, outcome.log.CompletionTokens, outcome.body)
		assert.Contains(t, outcome.log.Content, relay.MatchaEstimatedImageUsageNote)
	})

	t.Run("the client leaves after the first preview", func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		harness.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, partialEvent+partialEvent)
			w.(http.Flusher).Flush()
			<-stop
		}
		before := lastConsumeLog(t).Id
		ctx, cancel := context.WithCancel(context.Background())
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, harness.gateway.URL+"/v1/images/generations", strings.NewReader(imageBody(true, 1)))
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer "+relayTestToken)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		line, err := bufio.NewReader(response.Body).ReadString('\n')
		require.NoError(t, err)
		require.Contains(t, line, "partial_image")
		cancel()
		_ = response.Body.Close()
		waitFor(t, "the aborted request is billed", func() bool { return lastConsumeLog(t).Id > before })
		harness.waitIdle(t)

		log := lastConsumeLog(t)
		assert.Equal(t, 300, log.PromptTokens)
		assert.Equal(t, 3000, log.CompletionTokens)
		assert.Contains(t, log.Content, relay.MatchaEstimatedImageUsageNote)
	})

	t.Run("requests with usage are billed exactly as before", func(t *testing.T) {
		withUsage := "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"aGVsbG8=\",\"usage\":{\"input_tokens\":12,\"output_tokens\":345,\"total_tokens\":357}}\n\n"
		nonStream := `{"created":1730000000,"data":[{"b64_json":"aGVsbG8="}],"usage":{"input_tokens":12,"output_tokens":345,"total_tokens":357}}`
		for name, tc := range map[string]struct {
			respond func(http.ResponseWriter, int, capturedRequest)
			body    string
		}{
			"stream with usage": {stream(partialEvent + withUsage), imageBody(true, 1)},
			"non-stream": {func(w http.ResponseWriter, _ int, _ capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, nonStream)
			}, imageBody(false, 1)},
		} {
			t.Run(name, func(t *testing.T) {
				harness.upstream.respond = tc.respond
				patched := harness.post(t, "/v1/images/generations", tc.body)
				setOptionForTest(t, "matcha_image_stream_usage.enabled", "false", "true")
				original := harness.post(t, "/v1/images/generations", tc.body)

				require.Equal(t, http.StatusOK, patched.status, patched.body)
				assert.Equal(t, 12, patched.log.PromptTokens)
				assert.Equal(t, 345, patched.log.CompletionTokens)
				assert.Equal(t, original.quota, patched.quota)
				assert.Equal(t, original.log.Quota, patched.log.Quota)
				assert.NotContains(t, patched.log.Content, relay.MatchaEstimatedImageUsageNote)
			})
		}
	})

	t.Run("cheap requests cannot pull the estimate below the floor", func(t *testing.T) {
		for range 50 {
			require.NoError(t, model.LOG_DB.Create(&model.Log{Type: model.LogTypeConsume, ModelName: streamImageModel,
				PromptTokens: 1, CompletionTokens: 10}).Error)
		}
		harness.upstream.respond = stream(partialEvent + completedEvent)
		outcome := harness.post(t, "/v1/images/generations", imageBody(true, 1))
		require.Equal(t, http.StatusOK, outcome.status, outcome.body)
		assert.Equal(t, 1500, outcome.log.CompletionTokens)
		assert.GreaterOrEqual(t, outcome.log.PromptTokens, 1)
	})

	t.Run("without enough history the fallback per image is used", func(t *testing.T) {
		require.NoError(t, model.LOG_DB.Where("model_name = ?", streamImageModel).Delete(&model.Log{}).Error)
		harness.upstream.respond = stream(partialEvent + completedEvent)
		outcome := harness.post(t, "/v1/images/generations", imageBody(true, 1))
		require.Equal(t, http.StatusOK, outcome.status, outcome.body)
		assert.Equal(t, 1500, outcome.log.CompletionTokens)
		assert.Positive(t, outcome.log.PromptTokens)
		assert.Contains(t, outcome.log.Content, relay.MatchaEstimatedImageUsageNote)
	})

	t.Run("switched off it bills one token as before", func(t *testing.T) {
		setOptionForTest(t, "matcha_image_stream_usage.enabled", "false", "true")
		harness.upstream.respond = stream(partialEvent + completedEvent)
		outcome := harness.post(t, "/v1/images/generations", imageBody(true, 1))
		assert.Equal(t, 1, outcome.log.PromptTokens)
		assert.Equal(t, 0, outcome.log.CompletionTokens)
	})
}
