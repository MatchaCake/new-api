package service

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type urlFileServer struct {
	*httptest.Server
	hits atomic.Int64
	port string
}

func newURLFileServer(t *testing.T, handler http.HandlerFunc) *urlFileServer {
	t.Helper()
	server := &urlFileServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	_, server.port, _ = net.SplitHostPort(server.Listener.Addr().String())
	return server
}

// allowLocalFetch lets the protected client reach the test server on
// 127.0.0.1 and nothing else private: the IP whitelist holds only 127.0.0.1.
func allowLocalFetch(t *testing.T, port string) {
	t.Helper()
	configureSSRFTestFetchSetting(t)
	fetchSetting := system_setting.GetFetchSetting()
	fetchSetting.AllowPrivateIp = true
	fetchSetting.IpFilterMode = true
	fetchSetting.IpList = []string{"127.0.0.1/32"}
	fetchSetting.AllowedPorts = []string{port}
}

func setURLFetchOptions(t *testing.T, options map[string]string) {
	t.Helper()
	require.NoError(t, config.GlobalConfig.LoadFromDB(options))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
			"matcha_url_fetch.max_urls_per_request":  "20",
			"matcha_url_fetch.total_timeout_seconds": "60",
			"matcha_url_fetch.total_mb_per_request":  "64",
		}))
	})
}

func requestContext(t *testing.T) (*gin.Context, context.CancelFunc) {
	t.Helper()
	InitHttpClient()
	previous := constant.MaxFileDownloadMB
	constant.MaxFileDownloadMB = 64
	t.Cleanup(func() { constant.MaxFileDownloadMB = previous })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	return c, cancel
}

func loadURL(c *gin.Context, url string) error {
	_, err := LoadFileSource(c, types.NewURLFileSource(url), "token_counter")
	return err
}

func requireLimitError(t *testing.T, err error, text string) {
	t.Helper()
	var apiErr *types.NewAPIError
	require.True(t, errors.As(err, &apiErr), "want a limit error, got %v", err)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, types.ErrorCode(ErrorCodeURLDownloadLimit), apiErr.GetErrorCode())
	assert.Contains(t, apiErr.Error(), text)
}

// Fork-only: the URLs the site downloads for one request stay within a count,
// a total time and a total size, and stop when the client goes away.
func TestURLDownloadsStayWithinTheRequestBudget(t *testing.T) {
	payload := strings.Repeat("x", 700*1024)
	server := newURLFileServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte(payload))
	})
	allowLocalFetch(t, server.port)

	t.Run("count", func(t *testing.T) {
		setURLFetchOptions(t, map[string]string{"matcha_url_fetch.max_urls_per_request": "2"})
		server.hits.Store(0)
		c, _ := requestContext(t)
		require.NoError(t, loadURL(c, server.URL+"/a"))
		require.NoError(t, loadURL(c, server.URL+"/a"), "the same URL is downloaded once")
		require.NoError(t, loadURL(c, server.URL+"/b"))
		requireLimitError(t, loadURL(c, server.URL+"/c"), "at most 2")
		assert.Equal(t, int64(2), server.hits.Load())

		other, _ := requestContext(t)
		require.NoError(t, loadURL(other, server.URL+"/c"), "the count is per request")
	})

	t.Run("total size", func(t *testing.T) {
		setURLFetchOptions(t, map[string]string{"matcha_url_fetch.total_mb_per_request": "1"})
		c, _ := requestContext(t)
		require.NoError(t, loadURL(c, server.URL+"/1"))
		requireLimitError(t, loadURL(c, server.URL+"/2"), "exceed 1 MB")
	})

	t.Run("0 means unlimited", func(t *testing.T) {
		setURLFetchOptions(t, map[string]string{"matcha_url_fetch.max_urls_per_request": "0", "matcha_url_fetch.total_mb_per_request": "0"})
		c, _ := requestContext(t)
		for _, path := range []string{"/u1", "/u2", "/u3"} {
			require.NoError(t, loadURL(c, server.URL+path))
		}
	})
}

func TestURLDownloadsStopAtTheTotalTimeAndWhenTheClientLeaves(t *testing.T) {
	var serverSawCancel atomic.Bool
	server := newURLFileServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("slow"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			serverSawCancel.Store(true)
		case <-time.After(10 * time.Second):
		}
	})
	allowLocalFetch(t, server.port)

	t.Run("total time", func(t *testing.T) {
		setURLFetchOptions(t, map[string]string{"matcha_url_fetch.total_timeout_seconds": "1"})
		c, _ := requestContext(t)
		started := time.Now()
		requireLimitError(t, loadURL(c, server.URL+"/slow"), "longer than 1 seconds")
		assert.Less(t, time.Since(started), 3*time.Second)
		requireLimitError(t, loadURL(c, server.URL+"/next"), "longer than 1 seconds")
	})

	t.Run("client leaves", func(t *testing.T) {
		serverSawCancel.Store(false)
		c, cancel := requestContext(t)
		time.AfterFunc(200*time.Millisecond, cancel)
		started := time.Now()
		require.Error(t, loadURL(c, server.URL+"/slow"))
		assert.Less(t, time.Since(started), 3*time.Second)
		require.Eventually(t, serverSawCancel.Load, 3*time.Second, 10*time.Millisecond, "the download's connection is closed")
	})
}

// The limits do not weaken the SSRF protection, and a rejected URL no longer
// tells the user what a host name resolved to.
func TestURLDownloadsKeepTheSSRFProtection(t *testing.T) {
	server := newURLFileServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://10.1.2.3:"+r.URL.Query().Get("port")+"/internal", http.StatusFound)
	})

	t.Run("private address", func(t *testing.T) {
		configureSSRFTestFetchSetting(t)
		system_setting.GetFetchSetting().AllowedPorts = []string{server.port}
		c, _ := requestContext(t)
		err := loadURL(c, "http://localhost:"+server.port+"/a.png")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "127.0.0.1")
		assert.NotContains(t, err.Error(), "::1")
		assert.Contains(t, err.Error(), "could not be downloaded")
		require.Error(t, loadURL(c, server.URL+"/b.png"))
		assert.Zero(t, server.hits.Load())
	})

	t.Run("port outside the allowed list", func(t *testing.T) {
		configureSSRFTestFetchSetting(t)
		c, _ := requestContext(t)
		require.Error(t, loadURL(c, "http://93.184.215.14:1234/a.png"))
	})

	t.Run("redirect to a private address", func(t *testing.T) {
		allowLocalFetch(t, server.port)
		c, _ := requestContext(t)
		err := loadURL(c, server.URL+"/redirect?port="+server.port)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "10.1.2.3")
		assert.Equal(t, int64(1), server.hits.Load(), "only the first hop is fetched")
	})
}
