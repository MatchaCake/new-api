package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The chunks below follow a web chat bridge that parses ```tool_call``` blocks
// out of the reply text: the tool call arrives whole in one delta, and the
// usage counts only the reply text (here none), so completion_tokens is 0.
const (
	bridgeToolName = "read_file"
	bridgeToolArgs = `{"lines":5000,"path":"/tmp/mc-toolcheck/ledger-A.csv"}`
)

func bridgeToolCallStream(usage string) string {
	return strings.Join([]string{
		`data: {"choices":[{"delta":{"role":"assistant"},"finish_reason":null,"index":0}],"created":1797669269,"id":"chatcmpl-b5ee1eaa0eb4","model":"gemini-4-hydrogen","object":"chat.completion.chunk"}`,
		`data: {"choices":[{"delta":{"reasoning_content":"Reading your CSV files"},"finish_reason":null,"index":0}],"created":1797669269,"id":"chatcmpl-b5ee1eaa0eb4","model":"gemini-4-hydrogen","object":"chat.completion.chunk"}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"lines\":5000,\"path\":\"/tmp/mc-toolcheck/ledger-A.csv\"}","name":"read_file"},"id":"call_717e2cc3","index":0,"type":"function"}]},"finish_reason":null,"index":0}],"created":1797669269,"id":"chatcmpl-b5ee1eaa0eb4","model":"gemini-4-hydrogen","object":"chat.completion.chunk"}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls","index":0}],"created":1797669269,"id":"chatcmpl-b5ee1eaa0eb4","model":"gemini-4-hydrogen","object":"chat.completion.chunk"}`,
		`data: {"choices":[],"created":1797669269,"id":"chatcmpl-b5ee1eaa0eb4","model":"gemini-4-hydrogen","object":"chat.completion.chunk","usage":` + usage + `}`,
		`data: [DONE]`,
		``,
	}, "\n\n")
}

func runToolUsageStream(t *testing.T, format types.RelayFormat, omits bool, body string) (*dto.Usage, string) {
	t.Helper()
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	stream := true
	var info *relaycommon.RelayInfo
	var err error
	if format == types.RelayFormatClaude {
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info, err = relaycommon.GenRelayInfo(c, types.RelayFormatClaude, &dto.ClaudeRequest{Model: "gemini/gemini-4-hydrogen", Stream: &stream}, nil)
	} else {
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info, err = relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gemini/gemini-4-hydrogen", Stream: &stream}, nil)
	}
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{
		UpstreamModelName:    "gemini-4-hydrogen",
		ChannelOtherSettings: dto.ChannelOtherSettings{UsageOmitsToolCalls: omits},
	}
	info.ShouldIncludeUsage = true
	info.DisablePing = true

	usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assertSettledCompletionTokens(t, info, usage)
	return usage, recorder.Body.String()
}

// Settlement takes the usage recorded before conversion over the returned one,
// so tokens added only to the latter would be shown to the client and not billed.
// A recorded 0 falls back to the returned count.
func assertSettledCompletionTokens(t *testing.T, info *relaycommon.RelayInfo, usage *dto.Usage) {
	t.Helper()
	if recorded := info.Generation.Usage; recorded != nil && recorded.CompletionTokens > 0 {
		assert.Equal(t, usage.CompletionTokens, recorded.CompletionTokens)
		assert.Equal(t, usage.TotalTokens, recorded.TotalTokens)
	}
}

// An early chunk that reports only the prompt leaves the output to the local
// estimate, which covers the text and the tool call. Recording the tool call
// alone would take its place at settlement.
func TestOaiStreamHandler_UsageOmitsToolCallsKeepsLocalEstimate(t *testing.T) {
	const chunkEnd = `"object":"chat.completion.chunk"}`
	body := strings.Replace(bridgeToolCallStream(`null`), chunkEnd,
		strings.TrimSuffix(chunkEnd, "}")+`,"usage":{"prompt_tokens":3438,"completion_tokens":0,"total_tokens":3438}}`, 1)

	usage, out := runToolUsageStream(t, types.RelayFormatOpenAI, true, body)
	want, wantOut := runToolUsageStream(t, types.RelayFormatOpenAI, false, body)
	assert.Equal(t, tokenkit.Estimate("gemini-4-hydrogen", "Reading your CSV files"+bridgeToolName+bridgeToolArgs)+toolCallTokenOverhead, usage.CompletionTokens)
	assert.Equal(t, want.CompletionTokens, usage.CompletionTokens)
	assert.Equal(t, wantOut, out)
}

func expectedBridgeToolTokens(calls int, text string) int {
	return tokenkit.Count("gemini-4-hydrogen", text) + calls*toolCallTokenOverhead
}

func TestOaiStreamHandler_UsageOmitsToolCallsAddsToolCallTokens(t *testing.T) {
	body := bridgeToolCallStream(`{"completion_tokens":0,"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":3438}`)
	want := expectedBridgeToolTokens(1, bridgeToolName+bridgeToolArgs)
	require.Greater(t, want, toolCallTokenOverhead)

	usage, out := runToolUsageStream(t, types.RelayFormatOpenAI, true, body)
	assert.Equal(t, 3438, usage.PromptTokens, "prompt tokens stay as reported")
	assert.Equal(t, want, usage.CompletionTokens)
	assert.Equal(t, 3438+want, usage.TotalTokens)

	// The client sees the billed figures; the rest of the upstream usage is kept.
	var last dto.ChatCompletionsStreamResponse
	for frame := range strings.SplitSeq(out, "\n\n") {
		if strings.Contains(frame, `"usage"`) {
			require.NoError(t, common.UnmarshalJsonStr(strings.TrimPrefix(frame, "data: "), &last))
			assert.Contains(t, frame, `"reasoning_tokens":7`)
		}
	}
	require.NotNil(t, last.Usage)
	assert.Equal(t, want, last.Usage.CompletionTokens)
	assert.Equal(t, 3438+want, last.Usage.TotalTokens)
	assert.Equal(t, 1, strings.Count(out, `"usage"`))
}

func TestOaiStreamHandler_UsageOmitsToolCallsOffKeepsReportedUsage(t *testing.T) {
	body := bridgeToolCallStream(`{"completion_tokens":0,"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":3438}`)

	usage, out := runToolUsageStream(t, types.RelayFormatOpenAI, false, body)
	assert.Equal(t, 3438, usage.PromptTokens)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, 3438, usage.TotalTokens)
	assert.Contains(t, out, `"usage":{"completion_tokens":0,"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":3438}`)
}

func TestOaiStreamHandler_UsageOmitsToolCallsAddsToReportedText(t *testing.T) {
	// Text before the call: the bridge counted the text (12) but not the call.
	body := strings.Replace(bridgeToolCallStream(`{"completion_tokens":12,"prompt_tokens":3438,"total_tokens":3450}`),
		`{"reasoning_content":"Reading your CSV files"}`, `{"content":"I will read the ledger file first."}`, 1)
	want := 12 + expectedBridgeToolTokens(1, bridgeToolName+bridgeToolArgs)

	usage, _ := runToolUsageStream(t, types.RelayFormatOpenAI, true, body)
	assert.Equal(t, want, usage.CompletionTokens)
	assert.Equal(t, 3438+want, usage.TotalTokens)
}

func TestOaiStreamHandler_UsageOmitsToolCallsLeavesTextRepliesAlone(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"delta":{"role":"assistant"},"finish_reason":null,"index":0}],"id":"c1","model":"gemini-4-hydrogen","object":"chat.completion.chunk"}`,
		`data: {"choices":[{"delta":{"content":"Merged 2 ledgers into one workbook."},"finish_reason":null,"index":0}],"id":"c1","model":"gemini-4-hydrogen","object":"chat.completion.chunk"}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop","index":0}],"id":"c1","model":"gemini-4-hydrogen","object":"chat.completion.chunk"}`,
		`data: {"choices":[],"id":"c1","model":"gemini-4-hydrogen","object":"chat.completion.chunk","usage":{"completion_tokens":115,"prompt_tokens":4099,"reasoning_tokens":9,"total_tokens":4214}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	usage, out := runToolUsageStream(t, types.RelayFormatOpenAI, true, body)
	assert.Equal(t, 4099, usage.PromptTokens)
	assert.Equal(t, 115, usage.CompletionTokens)
	assert.Equal(t, 4214, usage.TotalTokens)
	assert.Contains(t, out, `"usage":{"completion_tokens":115,"prompt_tokens":4099,"reasoning_tokens":9,"total_tokens":4214}`)
}

func TestOaiStreamHandler_UsageOmitsToolCallsDoesNotDoubleCountFallback(t *testing.T) {
	// Without upstream usage the local fallback already counts the tool call.
	body := strings.Replace(bridgeToolCallStream(`null`), `,"usage":null`, ``, 1)

	off, _ := runToolUsageStream(t, types.RelayFormatOpenAI, false, body)
	on, _ := runToolUsageStream(t, types.RelayFormatOpenAI, true, body)
	assert.Greater(t, off.CompletionTokens, 0)
	assert.Equal(t, off.CompletionTokens, on.CompletionTokens)
}

func TestOaiStreamHandler_UsageOmitsToolCallsCountsSplitArguments(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"get_weather","arguments":""}}]}}],"model":"gemini-4-hydrogen"}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}],"model":"gemini-4-hydrogen"}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Singapore\"}"}}]}}],"model":"gemini-4-hydrogen"}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c2","type":"function","function":{"name":"get_time","arguments":"{}"}}]}}],"model":"gemini-4-hydrogen"}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"model":"gemini-4-hydrogen","usage":{"prompt_tokens":50,"completion_tokens":0,"total_tokens":50}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")
	want := expectedBridgeToolTokens(2, `get_weather{"city":"Singapore"}get_time{}`)

	usage, _ := runToolUsageStream(t, types.RelayFormatOpenAI, true, body)
	assert.Equal(t, want, usage.CompletionTokens)
	assert.Equal(t, 50+want, usage.TotalTokens)
}

func TestOaiStreamHandler_UsageOmitsToolCallsClaudeFormat(t *testing.T) {
	body := bridgeToolCallStream(`{"completion_tokens":0,"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":3438}`)
	want := expectedBridgeToolTokens(1, bridgeToolName+bridgeToolArgs)

	usage, out := runToolUsageStream(t, types.RelayFormatClaude, true, body)
	assert.Equal(t, 3438, usage.PromptTokens)
	assert.Equal(t, want, usage.CompletionTokens)
	assert.Contains(t, out, `"output_tokens":`+itoa(want))
}

func itoa(n int) string {
	b, _ := common.Marshal(n)
	return string(b)
}

func runToolUsageNonStream(t *testing.T, omits bool, body string) (*dto.Usage, string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gemini/gemini-4-hydrogen"}, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{
		UpstreamModelName:    "gemini-4-hydrogen",
		ChannelOtherSettings: dto.ChannelOtherSettings{UsageOmitsToolCalls: omits},
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	usage, apiErr := OpenaiHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assertSettledCompletionTokens(t, info, usage)
	return usage, recorder.Body.String()
}

const bridgeNonStreamToolCall = `{"choices":[{"finish_reason":"tool_calls","index":0,"message":{"content":null,"role":"assistant","tool_calls":[{"function":{"arguments":"{\"lines\":5000,\"path\":\"/tmp/mc-toolcheck/ledger-A.csv\"}","name":"read_file"},"id":"call_717e2cc3","index":0,"type":"function"}]}}],"created":1797669269,"id":"chatcmpl-b5ee1eaa0eb4","model":"gemini-4-hydrogen","object":"chat.completion","usage":{"completion_tokens":0,"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":3438}}`

func TestOpenaiHandler_UsageOmitsToolCallsAddsToolCallTokens(t *testing.T) {
	want := expectedBridgeToolTokens(1, bridgeToolName+bridgeToolArgs)

	usage, out := runToolUsageNonStream(t, true, bridgeNonStreamToolCall)
	assert.Equal(t, 3438, usage.PromptTokens)
	assert.Equal(t, want, usage.CompletionTokens)
	assert.Equal(t, 3438+want, usage.TotalTokens)
	assert.Contains(t, out, `"usage":{"completion_tokens":`+itoa(want)+`,"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":`+itoa(3438+want)+`}`)
}

func TestOpenaiHandler_UsageOmitsToolCallsOffKeepsReportedUsage(t *testing.T) {
	usage, out := runToolUsageNonStream(t, false, bridgeNonStreamToolCall)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.Equal(t, bridgeNonStreamToolCall, out)
}

// Without a reported usage the reply is billed at the local estimate, as on
// any other channel, and nothing is added to it.
func TestOpenaiHandler_UsageOmitsToolCallsKeepsLocalEstimate(t *testing.T) {
	body := strings.Replace(bridgeNonStreamToolCall, `"content":null`, `"content":"I will read it."`, 1)
	body = strings.Replace(body, `"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":3438`, `"prompt_tokens":0,"total_tokens":0`, 1)

	usage, out := runToolUsageNonStream(t, true, body)
	want, wantOut := runToolUsageNonStream(t, false, body)
	assert.Equal(t, tokenkit.Count("gemini-4-hydrogen", "I will read it."), usage.CompletionTokens)
	assert.Equal(t, want.CompletionTokens, usage.CompletionTokens)
	assert.Equal(t, want.TotalTokens, usage.TotalTokens)
	assert.Equal(t, wantOut, out)
}

// The Responses handlers record the very usage they return. A chat handler
// that did so too must not be billed for the omitted tokens twice.
func TestOmittedUsageIsAddedOnceToASharedUsage(t *testing.T) {
	usage := &dto.Usage{PromptTokens: 100, CompletionTokens: 12, TotalTokens: 112}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}
	info.Generation.Usage = usage
	newOmittedUsage(info).add(usage, 30)
	assert.Equal(t, 42, usage.CompletionTokens)
	assert.Equal(t, 142, usage.TotalTokens)
}

func TestChannelOtherSettingsUsageOmitsToolCallsJSON(t *testing.T) {
	var s dto.ChannelOtherSettings
	require.NoError(t, common.UnmarshalJsonStr(`{"usage_omits_tool_calls":true}`, &s))
	assert.True(t, s.UsageOmitsToolCalls)

	b, err := common.Marshal(dto.ChannelOtherSettings{})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "usage_omits_tool_calls", "off is omitted so existing settings JSON is unchanged")
}
