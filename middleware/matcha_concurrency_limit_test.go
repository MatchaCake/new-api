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
