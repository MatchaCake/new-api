package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fork-only: /api bodies are limited to 1 MB for users and anonymous callers
// and 16 MB for administrators, chosen after the route's auth has run.
func TestAPIRequestBodyLimitFollowsTheCallersRole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(MatchaAPIRequestBodyLimit())
	engine.POST("/api/:role", func(c *gin.Context) {
		switch c.Param("role") {
		case "admin":
			c.Set("role", common.RoleAdminUser)
		case "root":
			c.Set("role", common.RoleRootUser)
		case "user":
			c.Set("role", common.RoleCommonUser)
		}
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			status := http.StatusBadRequest
			if common.IsRequestBodyTooLargeError(err) {
				status = http.StatusRequestEntityTooLarge
			}
			c.String(status, err.Error())
			return
		}
		c.String(http.StatusOK, "%d", len(body))
	})
	send := func(path string, size int, chunked bool) *httptest.ResponseRecorder {
		var body io.Reader = strings.NewReader(strings.Repeat("x", size))
		if chunked {
			body = io.MultiReader(body) // hides the length: no Content-Length
		}
		request := httptest.NewRequest(http.MethodPost, path, body)
		if chunked {
			request.ContentLength = -1
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		return recorder
	}
	const mb = 1 << 20

	for name, tc := range map[string]struct {
		path    string
		size    int
		chunked bool
		want    int
	}{
		"user under 1 MB":          {"/api/user", mb - 1, false, http.StatusOK},
		"user at 1 MB":             {"/api/user", mb, false, http.StatusOK},
		"user over 1 MB":           {"/api/user", mb + 1, false, http.StatusRequestEntityTooLarge},
		"user over 1 MB chunked":   {"/api/user", 3 * mb, true, http.StatusRequestEntityTooLarge},
		"anonymous over 1 MB":      {"/api/anonymous", 2 * mb, false, http.StatusRequestEntityTooLarge},
		"admin at 5 MB":            {"/api/admin", 5 * mb, false, http.StatusOK},
		"root at 5 MB chunked":     {"/api/root", 5 * mb, true, http.StatusOK},
		"admin over 16 MB":         {"/api/admin", 16*mb + 1, false, http.StatusRequestEntityTooLarge},
		"admin over 16 MB chunked": {"/api/admin", 17 * mb, true, http.StatusRequestEntityTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := send(tc.path, tc.size, tc.chunked)
			assert.Equal(t, tc.want, recorder.Code, recorder.Body.String())
			if tc.want == http.StatusOK {
				assert.Equal(t, strconv.Itoa(tc.size), recorder.Body.String())
			}
		})
	}

	t.Run("the error repeats on later reads", func(t *testing.T) {
		for _, contentLength := range []int64{2 << 20, -1} {
			request := httptest.NewRequest(http.MethodPost, "/api/user", strings.NewReader(strings.Repeat("x", 2<<20)))
			request.ContentLength = contentLength
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = request
			body := &roleLimitedBody{c: c, body: request.Body, setting: operation_setting.GetMatchaAPIBodyLimitSetting()}
			_, err := io.ReadAll(body)
			require.True(t, common.IsRequestBodyTooLargeError(err), "content length %d: %v", contentLength, err)
			n, err := body.Read(make([]byte, 16))
			assert.Zero(t, n)
			assert.True(t, common.IsRequestBodyTooLargeError(err), "content length %d: %v", contentLength, err)
		}
	})

	t.Run("0 means no limit", func(t *testing.T) {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"matcha_api_body_limit.user_kb": "0"}))
		t.Cleanup(func() {
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"matcha_api_body_limit.user_kb": "1024"}))
		})
		assert.Equal(t, http.StatusOK, send("/api/user", 3*mb, false).Code)
	})
}
