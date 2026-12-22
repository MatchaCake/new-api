package middleware

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gateEngine serves one model route for user 4242 behind the admission gate,
// with the funding check off so no database is needed.
func gateEngine(t *testing.T, handler gin.HandlerFunc) *gin.Engine {
	t.Helper()
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"matcha_funding_precheck.enabled": "false"}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"matcha_funding_precheck.enabled": "true"}))
	})
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(gin.Recovery())
	engine.POST("/v1/chat/completions", RouteTag("relay"), func(c *gin.Context) { c.Set("id", 4242) }, MatchaModelRequestGate(), handler)
	return engine
}

func TestInFlightSlotIsReleasedWhenTheHandlerPanics(t *testing.T) {
	engine := gateEngine(t, func(c *gin.Context) {
		assert.Equal(t, 1, MatchaInFlightRequests(4242))
		panic("handler bug")
	})

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))

	assert.Equal(t, http.StatusInternalServerError, recorder.Code)
	assert.Zero(t, MatchaInFlightRequests(4242))
}

func TestConcurrentRequestsNeverGetMoreSlotsThanTheLimit(t *testing.T) {
	const limit, callers = 5, 64
	start := make(chan struct{})
	hold := make(chan struct{})
	var admitted, inside, peak atomic.Int64
	engine := gateEngine(t, func(c *gin.Context) {
		admitted.Add(1)
		now := inside.Add(1)
		for {
			seen := peak.Load()
			if now <= seen || peak.CompareAndSwap(seen, now) {
				break
			}
		}
		<-hold
		inside.Add(-1)
		c.Status(http.StatusOK)
	})

	var wg sync.WaitGroup
	codes := make(chan int, callers)
	for range callers {
		wg.Go(func() {
			<-start
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
			codes <- recorder.Code
		})
	}
	close(start)
	// Wait until every caller has either been refused or is holding a slot.
	deadline := time.Now().Add(5 * time.Second)
	for len(codes)+int(admitted.Load()) < callers && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	assert.Equal(t, int64(limit), admitted.Load())
	assert.Equal(t, limit, MatchaInFlightRequests(4242))
	close(hold)
	wg.Wait()
	close(codes)

	refused := 0
	for code := range codes {
		if code == http.StatusTooManyRequests {
			refused++
		}
	}
	assert.Equal(t, callers-limit, refused)
	assert.Equal(t, int64(limit), peak.Load())
	assert.Zero(t, MatchaInFlightRequests(4242))
}

// While an account's balance is being tipped away it gets no model request,
// and with a model request in progress no balance is tipped away.
func TestHoldAndModelRequestsExcludeEachOther(t *testing.T) {
	inHandler := make(chan struct{}, 1)
	finish := make(chan struct{})
	engine := gateEngine(t, func(c *gin.Context) {
		inHandler <- struct{}{}
		<-finish
	})
	request := func() int {
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
		return recorder.Code
	}
	release, ok := MatchaHoldModelRequests(4242)
	require.True(t, ok)
	second, ok := MatchaHoldModelRequests(4242)
	require.True(t, ok, "holds may overlap")
	assert.Equal(t, http.StatusTooManyRequests, request())
	release()
	assert.Equal(t, http.StatusTooManyRequests, request(), "still held once")
	other, ok := MatchaHoldModelRequests(4343)
	require.True(t, ok, "other accounts are separate")
	other()
	second()

	done := make(chan int)
	go func() { done <- request() }()
	<-inHandler
	_, ok = MatchaHoldModelRequests(4242)
	assert.False(t, ok)
	close(finish)
	assert.Equal(t, http.StatusOK, <-done)
	release, ok = MatchaHoldModelRequests(4242)
	require.True(t, ok)
	release()
	assert.Empty(t, matchaInFlight.holds)
	assert.Empty(t, matchaInFlight.counts)

	// With the limit off nothing is counted, so nothing can be held.
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"matcha_concurrency.max_in_flight_per_user": "0"}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"matcha_concurrency.max_in_flight_per_user": "5"}))
	})
	assert.False(t, MatchaModelRequestsCounted())
	_, ok = MatchaHoldModelRequests(4242)
	assert.False(t, ok)
}

func TestHoldNeverOverlapsAModelRequest(t *testing.T) {
	var requests, holds atomic.Int64
	var overlaps atomic.Int64
	engine := gateEngine(t, func(c *gin.Context) {
		requests.Add(1)
		if holds.Load() > 0 {
			overlaps.Add(1)
		}
		requests.Add(-1)
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 300 {
				engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
			}
		})
		wg.Go(func() {
			for range 300 {
				release, ok := MatchaHoldModelRequests(4242)
				if !ok {
					continue
				}
				holds.Add(1)
				if requests.Load() > 0 {
					overlaps.Add(1)
				}
				holds.Add(-1)
				release()
			}
		})
	}
	wg.Wait()
	assert.Zero(t, overlaps.Load())
}
