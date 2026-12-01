package router

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) lines() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Split(b.buf.String(), "\n")
}

// Fork-only: a long model name that does not exist (5000 characters on the
// live site, R14) no longer goes into the server log whole, neither in the
// error line nor in the access log line of its path; the client still gets
// the full name back.
func TestLongUnknownModelNamesAreTruncatedInTheServerLog(t *testing.T) {
	harness := newRelayHarness(t)
	harness.install(t, harness.newChannel(constant.ChannelTypeOpenAI, "sk-upstream"))
	captured := &lockedBuffer{}
	common.LogWriterMu.Lock()
	previousOut, previousErr := gin.DefaultWriter, gin.DefaultErrorWriter
	gin.DefaultWriter, gin.DefaultErrorWriter = captured, captured
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter, gin.DefaultErrorWriter = previousOut, previousErr
		common.LogWriterMu.Unlock()
	})
	engine := gin.New()
	middleware.SetUpLogger(engine)
	SetRelayRouter(engine)

	longName := strings.Repeat("m", 5000)
	for name, request := range map[string]*http.Request{
		"chat body": httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+longName+`","messages":[{"role":"user","content":"hi"}]}`)),
		"gemini path": httptest.NewRequest(http.MethodPost, "/v1beta/models/"+longName+":generateContent",
			strings.NewReader(`{"contents":[{"parts":[{"text":"hi"}]}]}`)),
	} {
		t.Run(name, func(t *testing.T) {
			request.Header.Set("Authorization", "Bearer "+relayTestToken)
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			require.GreaterOrEqual(t, recorder.Code, 400)
			assert.Contains(t, recorder.Body.String(), longName, "the client still sees the name it sent")
			var mentions int
			for _, line := range captured.lines() {
				if strings.Contains(line, strings.Repeat("m", 100)) {
					mentions++
					assert.Less(t, len(line), 1300, "log line: %.200s…", line)
				}
			}
			assert.Positive(t, mentions, "the request was logged")
		})
	}
}
