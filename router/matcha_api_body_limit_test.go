package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// Fork-only: the /api routes carry the body limit; a body larger than any
// caller may send is refused before the route's own middleware runs.
func TestAPIRoutesCarryTheBodyLimit(t *testing.T) {
	setupRelayRouterTestDB(t)
	engine := gin.New()
	SetApiRouter(engine)

	request := httptest.NewRequest(http.MethodPut, "/api/user/self", strings.NewReader(strings.Repeat("x", 17<<20)))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)

	assert.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code, recorder.Body.String())
}
