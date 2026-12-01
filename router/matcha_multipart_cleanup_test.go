package router

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Fork-only: a multipart request whose file part is larger than the in-memory
// limit leaves no temporary file behind once it has been handled. The gateway
// here runs RequestId first, as main.go does: it replaces c.Request, so
// net/http's own cleanup of the served request's form does not reach the forms
// the relay parses.
func TestMultipartTemporaryFilesAreRemovedAfterTheRequest(t *testing.T) {
	harness := newRelayHarness(t)
	harness.install(t, harness.newChannel(constant.ChannelTypeOpenAI, "sk-upstream"))
	engine := gin.New()
	engine.Use(middleware.RequestId())
	SetRelayRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)

	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)
	previousMB, previousCount := constant.MaxFileDownloadMB, constant.CountToken
	constant.MaxFileDownloadMB, constant.CountToken = 1, true // parts over 1 MB go to a temporary file
	t.Cleanup(func() { constant.MaxFileDownloadMB, constant.CountToken = previousMB, previousCount })

	for name, tc := range map[string]struct {
		path, field string
		parsed      func(status int, body string) bool
	}{
		"image edits": {"/v1/images/edits", "image", func(int, string) bool { return len(harness.upstream.captured()) == 1 }},
		// The file is no audio, so token counting fails after parsing the form.
		"audio transcription": {"/v1/audio/transcriptions", "file", func(status int, body string) bool {
			return bytes.Contains([]byte(body), []byte("audio duration"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			harness.upstream.reset()
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			require.NoError(t, writer.WriteField("model", relayTestModel))
			require.NoError(t, writer.WriteField("prompt", "make it blue"))
			part, err := writer.CreateFormFile(tc.field, "big.png")
			require.NoError(t, err)
			_, err = part.Write(bytes.Repeat([]byte{0x89}, 3<<20))
			require.NoError(t, err)
			require.NoError(t, writer.Close())

			request, err := http.NewRequest(http.MethodPost, gateway.URL+tc.path, &body)
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer "+relayTestToken)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			response, err := http.DefaultClient.Do(request)
			require.NoError(t, err)
			reply, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()

			require.True(t, tc.parsed(response.StatusCode, string(reply)), "the form was parsed: %d %s", response.StatusCode, reply)
			// The handler may still be finishing after the client has the reply.
			var names []string
			assert.Eventually(t, func() bool {
				entries, err := os.ReadDir(tempDir)
				require.NoError(t, err)
				names = names[:0]
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				return len(names) == 0
			}, 2*time.Second, 10*time.Millisecond, "temporary files left behind: %v", names)
		})
	}
}
