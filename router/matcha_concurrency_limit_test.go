package router

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Upstream tests in this package fire more than five concurrent requests from
// one account to test other things. The package runs with the limit off; the
// test below switches it on itself.
func init() {
	if err := config.GlobalConfig.LoadFromDB(map[string]string{"matcha_concurrency.max_in_flight_per_user": "0"}); err != nil {
		panic(err)
	}
}

type chatResult struct {
	status int
	body   string
}

func postChat(ctx context.Context, gatewayURL, body string) (chatResult, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, gatewayURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return chatResult{}, err
	}
	request.Header.Set("Authorization", "Bearer "+relayTestToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return chatResult{}, err
	}
	defer response.Body.Close()
	received, err := io.ReadAll(response.Body)
	return chatResult{status: response.StatusCode, body: string(received)}, err
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Fork-only: one account has at most matcha_concurrency.max_in_flight_per_user
// (default 5) model requests in progress; the next one gets a 429 before its
// body is read, and every way a request can end gives its slot back.
func TestModelRequestsInProgressPerAccountAreCapped(t *testing.T) {
	harness := newRelayHarness(t)
	harness.install(t, harness.newChannel(constant.ChannelTypeOpenAI, "sk-upstream"))
	setOptionForTest(t, "matcha_concurrency.max_in_flight_per_user", "5", "0")
	inFlight := func() int { return middleware.MatchaInFlightRequests(harness.userID) }

	t.Run("the sixth concurrent request is refused and the slots come back", func(t *testing.T) {
		unblock := make(chan struct{})
		var unblockOnce sync.Once
		release := func() { unblockOnce.Do(func() { close(unblock) }) }
		// Without the limit the sixth request would wait on the upstream too;
		// let it finish so the test fails instead of hanging.
		time.AfterFunc(3*time.Second, release)
		var arrived atomic.Int64
		harness.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) {
			arrived.Add(1)
			<-unblock
			writeChat(w, request)
		}
		results := make(chan chatResult, 5)
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				result, err := postChat(context.Background(), harness.gateway.URL, relayTestBody)
				if err != nil {
					result = chatResult{body: err.Error()}
				}
				results <- result
			})
		}
		waitFor(t, "five requests reach the upstream", func() bool { return arrived.Load() == 5 })
		assert.Equal(t, 5, inFlight())

		// The sixth goes through an in-process copy of the routes so the test
		// can see whether its body was touched.
		engine := gin.New()
		SetRelayRouter(engine)
		sixthBody := &watchedBody{reader: strings.NewReader(relayTestBody)}
		sixth := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", sixthBody)
		sixth.Header.Set("Authorization", "Bearer "+relayTestToken)
		sixth.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, sixth)
		assert.Equal(t, http.StatusTooManyRequests, recorder.Code)
		assert.False(t, sixthBody.read.Load(), "the refused request's body is not read")
		reply := gjson.Parse(recorder.Body.String())
		assert.Equal(t, middleware.ErrorCodeTooManyConcurrentRequests, reply.Get("error.code").String())
		assert.Contains(t, reply.Get("error.message").String(), "同时进行的请求太多，请等前面的完成")
		assert.Contains(t, reply.Get("error.message").String(), "Too many requests in progress at the same time")
		assert.Equal(t, int64(5), arrived.Load(), "the refused request never reaches the upstream")

		release()
		wg.Wait()
		close(results)
		for result := range results {
			assert.Equal(t, http.StatusOK, result.status, result.body)
		}
		waitFor(t, "all slots are released", func() bool { return inFlight() == 0 })

		harness.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) { writeChat(w, request) }
		result, err := postChat(context.Background(), harness.gateway.URL, relayTestBody)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, result.status, result.body)
	})

	t.Run("an upstream error releases the slot", func(t *testing.T) {
		harness.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"boom","type":"server_error"}}`)
		}
		result, err := postChat(context.Background(), harness.gateway.URL, relayTestBody)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, result.status, 400)
		waitFor(t, "the slot is released", func() bool { return inFlight() == 0 })
	})

	t.Run("a client leaving in the middle of a stream releases the slot", func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		harness.upstream.respond = func(w http.ResponseWriter, _ int, _ capturedRequest) {
			w.Header().Set("Content-Type", "text/event-stream")
			first := strings.SplitAfter(chatStream, "\n\n")[0]
			_, _ = io.WriteString(w, first+strings.Replace(first, `"hi"`, `" there"`, 1))
			w.(http.Flusher).Flush()
			<-stop // the upstream never finishes the stream on its own
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, harness.gateway.URL+"/v1/chat/completions",
			strings.NewReader(strings.Replace(relayTestBody, `"messages"`, `"stream":true,"messages"`, 1)))
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer "+relayTestToken)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		line, err := bufio.NewReader(response.Body).ReadString('\n')
		require.NoError(t, err)
		require.Contains(t, line, "chat.completion.chunk")
		assert.Equal(t, 1, inFlight())

		cancel()
		_ = response.Body.Close()
		waitFor(t, "the slot is released after the client left", func() bool { return inFlight() == 0 })
	})

	t.Run("0 means unlimited", func(t *testing.T) {
		setOptionForTest(t, "matcha_concurrency.max_in_flight_per_user", "0", "5")
		unblock := make(chan struct{})
		var arrived atomic.Int64
		harness.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) {
			arrived.Add(1)
			<-unblock
			writeChat(w, request)
		}
		var wg sync.WaitGroup
		for range 7 {
			wg.Go(func() { _, _ = postChat(context.Background(), harness.gateway.URL, relayTestBody) })
		}
		waitFor(t, "seven requests reach the upstream", func() bool { return arrived.Load() == 7 })
		close(unblock)
		wg.Wait()
	})
}
