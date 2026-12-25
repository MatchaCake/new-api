package controller

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// When a stream stops before its usage, a Claude or Gemini client pays for the
// output it got, exactly as a chat client does.
func TestInterruptedStreamChargesEveryFormatAlike(t *testing.T) {
	require.NoError(t, i18n.Init())
	const text = `{"choices":[{"index":0,"delta":{"content":"The answer is 42. Now a long explanation"}}]}`
	const call = `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"/tm"}}]}}]}`
	image := `{"choices":[{"index":0,"delta":{"content":"![image](data:image/png;base64,` + strings.Repeat("iVBORw0KGgo", 500) + `"}}]}`
	for _, tc := range []struct {
		name     string
		chunks   []string
		min, max int // output tokens
	}{
		{"text", []string{text}, 5, 40},
		{"tool call", []string{text, call}, 20, 80},
		{"error", []string{text, `{"error":{"message":"overloaded","type":"server_error"}}`}, 5, 40},
		{"prompt reported first", []string{`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`, text, call}, 20, 80},
		{"image", []string{text, image}, 1125, 1170},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := map[types.RelayFormat]int{}
			for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude, types.RelayFormatGemini} {
				t.Run(string(format), func(t *testing.T) {
					fixture := newResponsesWSBillingTest(t, `tier("tokens", p*2 + c*2)`, nil)
					require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"perf_metrics_setting.enabled": "false"}))
					fixture.channel.SetOtherSettings(dto.ChannelOtherSettings{UsageOmitsToolCalls: true, UsageImageOutputTokens: map[string]int{"ws-billing": 1120}})
					require.NoError(t, model.DB.Model(fixture.channel).Update("settings", fixture.channel.OtherSettings).Error)
					fixture.httpUpstream = func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: "+strings.Join(tc.chunks, "\n\ndata: ")+"\n\n")
					}
					recorder := fixture.relayText(t, format, true)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

					var entry model.Log
					require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).First(&entry).Error)
					assert.GreaterOrEqual(t, entry.CompletionTokens, tc.min)
					assert.LessOrEqual(t, entry.CompletionTokens, tc.max)
					assertResponsesWSAccounting(t, fixture, []int{entry.PromptTokens + entry.CompletionTokens})
					output[format] = entry.CompletionTokens
				})
			}
			assert.Equal(t, output[types.RelayFormatOpenAI], output[types.RelayFormatClaude])
			assert.Equal(t, output[types.RelayFormatOpenAI], output[types.RelayFormatGemini])
		})
	}
}
