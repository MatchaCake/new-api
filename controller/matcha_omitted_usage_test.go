package controller

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// omittedUsageReply is one upstream reply, as stream chunks and as one body.
type omittedUsageReply struct {
	name   string
	chunks []string
	body   string
	sent   string // reaches the client
	// charged is prompt + completion tokens; the test prices both at 1 quota.
	charged int
}

const (
	omittedUsageImage = `![image](data:image/png;base64,iVBORw0KGgo=)`
	omittedUsageArgs  = `{"path":"/tmp/ledger-A.csv"}`
	omittedUsageCall  = `"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"/tmp/ledger-A.csv\"}"}}]`
)

func omittedUsageReplies() []omittedUsageReply {
	call := tokenkit.Count("gpt-4o", "read_file"+omittedUsageArgs) + 7
	const text = `{"choices":[{"index":0,"delta":{"content":"I will read it."}}]}`
	const toolCall = `{"choices":[{"index":0,"delta":{` + omittedUsageCall + `}}]}`
	const stop = `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`
	body := func(content, usage string) string {
		return `{"id":"c","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":` +
			content + `,` + omittedUsageCall + `}}],"usage":` + usage + `}`
	}
	const none = `{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}`
	const some = `{"prompt_tokens":100,"completion_tokens":12,"total_tokens":112}`
	const imageUsage = `{"prompt_tokens":33,"completion_tokens":18,"total_tokens":51}`
	const imageBody = `{"id":"c","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Two: ` +
		omittedUsageImage + omittedUsageImage + `"}}],"usage":` + imageUsage + `}`
	image := []string{`{"choices":[{"index":0,"delta":{"content":"Two: ![image](data:ima"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"ge/png;base64,iVBORw0KGgo=)` + omittedUsageImage + `"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`}
	return []omittedUsageReply{
		{"only a tool call", []string{toolCall, stop, `{"choices":[],"usage":` + none + `}`}, body(`null`, none), "read_file", 100 + call},
		{"text and a tool call", []string{text, toolCall, stop, `{"choices":[],"usage":` + some + `}`}, body(`"I will read it."`, some), "read_file", 112 + call},
		{"usage before the last two chunks", []string{text, toolCall, `{"choices":[],"usage":` + some + `}`, stop, `{"choices":[]}`}, "", "read_file", 112 + call},
		{"usage before the finish chunk", []string{text, toolCall, `{"choices":[],"usage":` + some + `}`, stop}, "", "read_file", 112 + call},
		{"usage after the finish chunk, with an empty choice", []string{text, toolCall, stop, `{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":` + some + `}`}, "", "read_file", 112 + call},
		{"images", append(image[:3:3], `{"choices":[],"usage":`+imageUsage+`}`), imageBody, "iVBORw0KGgo=", 51 + 2*1120},
		{"images, usage before the last two chunks", append(image[:2:2], `{"choices":[],"usage":`+imageUsage+`}`, image[2], `{"choices":[]}`), "", "iVBORw0KGgo=", 51 + 2*1120},
	}
}

// What a channel's upstream leaves out of its usage has to reach the wallet,
// not only the usage shown to the client: settlement reads the numbers recorded
// before the reply is converted.
func TestOmittedUsageIsCharged(t *testing.T) {
	require.NoError(t, i18n.Init())
	formats := map[string]types.RelayFormat{"chat": types.RelayFormatOpenAI, "claude": types.RelayFormatClaude, "gemini": types.RelayFormatGemini}
	for _, reply := range omittedUsageReplies() {
		for name, format := range formats {
			for _, stream := range []bool{true, false} {
				if !stream && reply.body == "" {
					continue
				}
				t.Run(reply.name+"/"+name+map[bool]string{true: "/stream", false: "/json"}[stream], func(t *testing.T) {
					fixture := newResponsesWSBillingTest(t, `tier("tokens", p*2 + c*2)`, nil)
					// Its health samples stay in memory and would show up in the model square tests.
					require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"perf_metrics_setting.enabled": "false"}))
					fixture.channel.SetOtherSettings(dto.ChannelOtherSettings{UsageOmitsToolCalls: true, UsageImageOutputTokens: map[string]int{"ws-billing": 1120}})
					require.NoError(t, model.DB.Model(fixture.channel).Update("settings", fixture.channel.OtherSettings).Error)
					fixture.httpUpstream = func(w http.ResponseWriter, _ *http.Request) {
						if !stream {
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, reply.body)
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: "+strings.Join(reply.chunks, "\n\ndata: ")+"\n\ndata: [DONE]\n\n")
					}
					recorder := fixture.relayText(t, format, stream)
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					assert.Contains(t, recorder.Body.String(), reply.sent)
					assertResponsesWSAccounting(t, fixture, []int{reply.charged})
					if stream && format == types.RelayFormatClaude {
						var entry model.Log
						require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).First(&entry).Error)
						assertClaudeStreamEnd(t, recorder.Body.String(), entry.CompletionTokens)
					}
				})
			}
		}
	}
}

// assertClaudeStreamEnd checks that a Messages stream ends exactly once and
// tells the client the output that was billed.
func assertClaudeStreamEnd(t *testing.T, body string, output int) {
	t.Helper()
	for _, event := range []string{"message_start", "message_delta", "message_stop"} {
		assert.Equal(t, 1, strings.Count(body, "event: "+event+"\n"), event)
	}
	assert.NotContains(t, body, "event: error\n")
	_, end, _ := strings.Cut(body, "event: message_delta\n")
	assert.Contains(t, end, fmt.Sprintf(`"output_tokens":%d,`, output))
}

// Some gateways put the usage on a chunk of its own that still has a choice: an
// empty delta with a null finish_reason, after the chunk with the real one. The
// last two chunks are as captured from one of them. A Messages client got no
// end of the message from these.
func TestClaudeStreamEndsWhenUsageFollowsTheFinishChunk(t *testing.T) {
	require.NoError(t, i18n.Init())
	fixture := newResponsesWSBillingTest(t, `tier("tokens", p*2 + c*2)`, nil)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"perf_metrics_setting.enabled": "false"}))
	const common = `"id":"01a2ada50cbaffed","object":"chat.completion.chunk"`
	chunks := []string{
		`{"choices":[{"delta":{"role":"assistant","reasoning_content":"Count."},"finish_reason":null,"index":0}],` + common + `,"usage":null}`,
		`{"choices":[{"delta":{"role":"assistant","content":"1\n2"},"finish_reason":null,"index":0}],` + common + `,"usage":null}`,
		`{"choices":[{"delta":{"role":"assistant"},"finish_reason":"stop","index":0}],` + common + `,"usage":null}`,
		`{"choices":[{"delta":{},"finish_reason":null,"index":0}],` + common + `,"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"cached_tokens":0,"completion_thinking_tokens":38,"completion_tokens":62,"completion_tokens_details":{"accepted_prediction_tokens":0,"audio_tokens":0,"cached_tokens":0,"reasoning_tokens":38,"rejected_prediction_tokens":0},"prompt_tokens":18,"total_tokens":80}}`,
	}
	fixture.httpUpstream = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+strings.Join(chunks, "\n\ndata: ")+"\n\ndata: [DONE]\n\n")
	}
	recorder := fixture.relayText(t, types.RelayFormatClaude, true)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assertClaudeStreamEnd(t, recorder.Body.String(), 62)
	assert.Contains(t, recorder.Body.String(), `"input_tokens":18,`)
	assert.Contains(t, recorder.Body.String(), `"stop_reason":"end_turn"`)
	assertResponsesWSAccounting(t, fixture, []int{80})
}
