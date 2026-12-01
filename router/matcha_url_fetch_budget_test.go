package router

import (
	"bytes"
	"image"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func streamChatWithImageURLs(urls []string) string {
	parts := []string{`{"type":"text","text":"what is in these?"}`}
	for _, url := range urls {
		parts = append(parts, `{"type":"image_url","image_url":{"url":"`+url+`"}}`)
	}
	return `{"model":"` + relayTestModel + `","stream":true,"max_tokens":16,"messages":[{"role":"user","content":[` + strings.Join(parts, ",") + `]}]}`
}

// Fork-only: a streamed request whose URLs the site would download for token
// counting is refused with a 400 before any download when it lists more than
// matcha_url_fetch.max_urls_per_request URLs; a few URLs work as before, and a
// refused URL does not tell the user what its host name resolved to.
func TestRequestURLDownloadsAreCappedAndQuiet(t *testing.T) {
	harness := newRelayHarness(t)
	harness.install(t, harness.newChannel(constant.ChannelTypeOpenAI, "sk-upstream"))
	// The live defaults: count tokens, download media of streamed requests.
	previousMB, previousCount, previousMedia, previousNotStream := constant.MaxFileDownloadMB, constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream
	constant.MaxFileDownloadMB, constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = 64, true, true, false
	t.Cleanup(func() {
		constant.MaxFileDownloadMB, constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = previousMB, previousCount, previousMedia, previousNotStream
	})

	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 8, 8))))
	var hits atomic.Int64
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(picture.Bytes())
	}))
	t.Cleanup(files.Close)
	_, port, _ := net.SplitHostPort(files.Listener.Addr().String())

	fetchSetting := system_setting.GetFetchSetting()
	original := *fetchSetting
	t.Cleanup(func() { *fetchSetting = original })
	fetchSetting.EnableSSRFProtection = true
	fetchSetting.AllowPrivateIp = true
	fetchSetting.IpFilterMode = true
	fetchSetting.IpList = []string{"127.0.0.1/32"}
	fetchSetting.DomainFilterMode = false
	fetchSetting.DomainList = nil
	fetchSetting.AllowedPorts = []string{port}
	fetchSetting.ApplyIPFilterForDomain = true
	service.InitHttpClient()

	urls := make([]string, 21)
	for i := range urls {
		urls[i] = files.URL + "/" + string(rune('a'+i)) + ".png"
	}

	t.Run("more than 20 URLs", func(t *testing.T) {
		hits.Store(0)
		outcome := harness.post(t, "/v1/chat/completions", streamChatWithImageURLs(urls))
		assert.Equal(t, http.StatusBadRequest, outcome.status, outcome.body)
		assert.Equal(t, service.ErrorCodeURLDownloadLimit, gjson.Get(outcome.body, "error.code").String())
		assert.Contains(t, gjson.Get(outcome.body, "error.message").String(), "at most 20")
		assert.Zero(t, hits.Load(), "nothing is downloaded")
		assert.Empty(t, harness.upstream.captured())
	})

	t.Run("a few URLs work as before", func(t *testing.T) {
		hits.Store(0)
		harness.upstream.reset()
		outcome := harness.post(t, "/v1/chat/completions", streamChatWithImageURLs(urls[:3]))
		assert.Equal(t, http.StatusOK, outcome.status, outcome.body)
		assert.Equal(t, int64(3), hits.Load())
		assert.Len(t, harness.upstream.captured(), 1)
	})

	t.Run("a refused URL does not reveal the resolved address", func(t *testing.T) {
		fetchSetting.IpFilterMode = false
		fetchSetting.IpList = nil
		fetchSetting.AllowPrivateIp = false
		harness.upstream.reset()
		outcome := harness.post(t, "/v1/chat/completions", streamChatWithImageURLs([]string{"http://localhost:" + port + "/x.png"}))
		assert.GreaterOrEqual(t, outcome.status, 400, outcome.body)
		assert.NotContains(t, outcome.body, "127.0.0.1")
		assert.NotContains(t, outcome.body, "::1")
		assert.Empty(t, harness.upstream.captured())
	})
}
