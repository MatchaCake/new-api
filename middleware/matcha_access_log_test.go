package middleware

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// Administrators paste complete channel keys into the channel search.
func TestAccessLogMasksOnlyTheChannelSearchKeyword(t *testing.T) {
	previousWriter := gin.DefaultWriter
	t.Cleanup(func() { gin.DefaultWriter = previousWriter })
	const key = "sk-channel-0123456789abcdef"

	logged := func(target string) (line, received string) {
		var output bytes.Buffer
		gin.DefaultWriter = &output
		router := gin.New()
		SetUpLogger(router)
		router.NoRoute(func(c *gin.Context) { received = c.Query("keyword") })
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
		return output.String(), received
	}

	for _, target := range []string{
		"/api/channel/search?keyword=" + key + "&group=default&p=1",
		"/api/channel/search?group=default&p=1&keyword=first&keyword=" + key,
		"/api/channel/search?group=default&p=1&%6beyword=" + key,
		"/api/%63hannel/search?group=default&p=1&keyword=" + key,
		"/api/channel/search/?group=default&p=1&keyword=" + key,
	} {
		line, received := logged(target)
		assert.NotContains(t, line, key, target)
		assert.Contains(t, line, "keyword=%2A%2A%2Amasked%2A%2A%2A", target)
		assert.Contains(t, line, "group=default", target)
		assert.Contains(t, line, "p=1", target)
		assert.NotEmpty(t, received, "the handler still gets the keyword")
	}
	for _, target := range []string{
		"/api/user/search?keyword=alice&p=1",
		"/api/channel/searches?keyword=alice&p=1",
		"/api/user/topup/self?keyword=USR1NO1&p=1",
	} {
		line, _ := logged(target)
		assert.Contains(t, line, target)
	}
	line, _ := logged("/api/channel/search?group=default&p=1")
	assert.Contains(t, line, "/api/channel/search?group=default&p=1")
}
