package middleware

// Fork-only (抹茶公益站): at most matcha_concurrency.max_in_flight_per_user
// model requests per account in progress at once (default 5, 0 = unlimited).
//
// The slot is taken in matchaAdmitModelRequest, after the funding check and
// before the body is read, and released when the rest of the chain returns:
// normal completion, the end of a stream, an upstream error, a client that
// went away (the relay returns once its context is cancelled) or a panic
// (released while unwinding, before gin's recovery answers). A WebSocket
// connection holds one slot for its lifetime; the response.create events it
// carries run through TokenAuth again on an internal engine without a route
// tag and do not take a second one. Like ModelRequestRateLimit, there is no
// exemption for administrators. Counts are kept in memory: the site runs a
// single instance.

import (
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

// ErrorCodeTooManyConcurrentRequests is the stable error code of the 429.
const ErrorCodeTooManyConcurrentRequests = "too_many_concurrent_requests"

type inFlightCounter struct {
	mu     sync.Mutex
	counts map[int]int
}

var matchaInFlight = &inFlightCounter{counts: map[int]int{}}

func (l *inFlightCounter) acquire(userId, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts[userId] >= limit {
		return false
	}
	l.counts[userId]++
	return true
}

func (l *inFlightCounter) release(userId int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts[userId] <= 1 {
		delete(l.counts, userId)
		return
	}
	l.counts[userId]--
}

// MatchaInFlightRequests is how many model requests of the account hold a
// slot right now.
func MatchaInFlightRequests(userId int) int {
	matchaInFlight.mu.Lock()
	defer matchaInFlight.mu.Unlock()
	return matchaInFlight.counts[userId]
}

// TooManyConcurrentRequestsMessage is the bilingual text of the 429.
func TooManyConcurrentRequestsMessage(limit int) string {
	return fmt.Sprintf("同时进行的请求太多，请等前面的完成（每个账号最多同时 %d 个）。"+
		" Too many requests in progress at the same time; please wait for earlier ones to finish (at most %d per account).", limit, limit)
}

// acquireModelRequestSlot takes a slot for the request's account. When none
// is free it answers 429 and returns ok=false. release must be called once the
// request has finished; it is a no-op when no slot was taken.
func acquireModelRequestSlot(c *gin.Context) (release func(), ok bool) {
	limit := operation_setting.GetMatchaConcurrencySetting().MaxInFlightPerUser
	userId := c.GetInt("id")
	if limit <= 0 || userId <= 0 || c.GetString(RouteTagKey) == "" {
		return func() {}, true
	}
	if !matchaInFlight.acquire(userId, limit) {
		abortMatchaRelayError(c, types.NewErrorWithStatusCode(errors.New(TooManyConcurrentRequestsMessage(limit)),
			ErrorCodeTooManyConcurrentRequests, http.StatusTooManyRequests,
			types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog()))
		logger.LogWarn(c, common.LogText("user %d already has %d model requests in progress; answered 429 %s", userId, limit, ErrorCodeTooManyConcurrentRequests))
		return nil, false
	}
	return func() { matchaInFlight.release(userId) }, true
}
