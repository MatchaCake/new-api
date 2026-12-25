package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runConvertedStream relays one chat stream to a client of the given format and
// returns the usage of the handler, what settlement recorded, and the reply.
func runConvertedStream(t *testing.T, format types.RelayFormat, settings dto.ChannelOtherSettings, chunks ...string) (*dto.Usage, *relaycommon.RelayInfo, string) {
	t.Helper()
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	const model = "gemini/gemini-4-hydrogen"
	stream := true
	path, request := "/v1/chat/completions", dto.Request(&dto.GeneralOpenAIRequest{Model: model, Stream: &stream})
	switch format {
	case types.RelayFormatClaude:
		path, request = "/v1/messages", &dto.ClaudeRequest{Model: model, Stream: &stream}
	case types.RelayFormatGemini:
		path, request = "/v1beta/models/"+model+":streamGenerateContent", &dto.GeminiChatRequest{}
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(string(constant.ContextKeyOriginalModel), model)
	c.Request = httptest.NewRequest(http.MethodPost, path, nil)
	info, err := relaycommon.GenRelayInfo(c, format, request, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gemini-4-hydrogen", ChannelOtherSettings: settings}
	info.IsStream, info.DisablePing, info.ShouldIncludeUsage = true, true, true
	info.SetEstimatePromptTokens(11)

	body := "data: " + strings.Join(chunks, "\n\ndata: ") + "\n\n"
	usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	return usage, info, recorder.Body.String()
}

const (
	convertedThinking = `{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Reading the ledger."}}]}`
	convertedText     = `{"choices":[{"index":0,"delta":{"content":"The total is 42."}}]}`
	convertedTool     = `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`
	convertedToolMore = `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"/tmp/led"}}]}}]}`
	convertedStop     = `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	convertedError    = `{"error":{"message":"upstream failed","type":"server_error"}}`
)

// A stream that ends without usage is charged for what it delivered, and all
// client formats pay the same for the same chunks.
func TestOaiStreamHandlerEstimatesConvertedFormatsLikeChat(t *testing.T) {
	image := `{"choices":[{"index":0,"delta":{"content":"![image](data:image/png;base64,` + strings.Repeat("iVBORw0KGgo", 200) + `"}}]}`
	const thought, said = "Reading the ledger.", "The total is 42."
	for _, tc := range []struct {
		name   string
		chunks []string
		text   string
		extra  int
	}{
		{"cut in the text", []string{convertedThinking, convertedText}, thought + said, 0},
		{"cut in a tool call", []string{convertedText, convertedTool, convertedToolMore}, said + `read_file{"path":"/tmp/led`, 7},
		{"only part of a tool call", []string{convertedTool}, `read_file{"path":`, 7},
		{"error after text", []string{convertedText, convertedError, "[DONE]"}, said, 0},
		{"finished without usage", []string{convertedThinking, convertedText, convertedStop, "[DONE]"}, thought + said, 0},
		{"image cut halfway", []string{convertedText, image}, said + "![image](", perImageTokens},
		{"nothing said", []string{`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`}, "", 0},
	} {
		want := tokenkit.Estimate("gemini-4-hydrogen", tc.text) + tc.extra
		for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude, types.RelayFormatGemini} {
			t.Run(tc.name+"/"+string(format), func(t *testing.T) {
				settings := imageSettings("gemini/gemini-4-hydrogen")
				settings.UsageOmitsToolCalls = true
				usage, info, _ := runConvertedStream(t, format, settings, tc.chunks...)
				assert.Equal(t, 11, usage.PromptTokens)
				assert.Equal(t, want, usage.CompletionTokens)
				assert.Nil(t, info.Generation.Usage, "settlement uses the returned usage")
			})
		}
	}
}

// A relay that runs in a chat mode has its text gathered by processTokenData
// already, whatever format the client gets.
func TestCollectConvertedReplyLeavesChatModesAlone(t *testing.T) {
	for mode, want := range map[int]string{
		relayconstant.RelayModeUnknown:         "The total is 42.",
		relayconstant.RelayModeGemini:          "The total is 42.",
		relayconstant.RelayModeChatCompletions: "",
		relayconstant.RelayModeCompletions:     "",
	} {
		var reply strings.Builder
		var calls int
		collectConvertedReply(&relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, RelayMode: mode}, convertedText, &reply, &calls)
		assert.Equal(t, want, reply.String())
	}
}

// A client that gets a regular end of the message is told the estimate it pays.
func TestOaiStreamHandlerTellsConvertedClientsTheEstimate(t *testing.T) {
	want := tokenkit.Estimate("gemini-4-hydrogen", "The total is 42.")
	require.Positive(t, want)
	for format, count := range map[types.RelayFormat]string{types.RelayFormatClaude: `"output_tokens":`, types.RelayFormatGemini: `"candidatesTokenCount":`} {
		usage, _, out := runConvertedStream(t, format, dto.ChannelOtherSettings{}, convertedText, convertedStop, "[DONE]")
		assert.Equal(t, want, usage.CompletionTokens)
		assert.Contains(t, out, count+itoa(want), format)
	}
}

// Reported usage is never topped up from the text, wherever it arrives, and an
// estimate for a gateway that forwards usage without an output count is made
// once, from the same text for every format.
func TestOaiStreamHandlerKeepsReportedUsageOfConvertedFormats(t *testing.T) {
	const reported = `{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105}}`
	const forwarded = `{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100,"billing_usage":{"source":"oai_chat","semantic":"openai","openai_usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}}}`
	for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude, types.RelayFormatGemini} {
		t.Run(string(format), func(t *testing.T) {
			for _, chunks := range [][]string{
				{convertedText, convertedStop, reported, "[DONE]"},
				{convertedText, reported, convertedText},
			} {
				_, info, _ := runConvertedStream(t, format, dto.ChannelOtherSettings{}, chunks...)
				require.NotNil(t, info.Generation.Usage)
				assert.Equal(t, 5, info.Generation.Usage.CompletionTokens)
			}
			_, info, _ := runConvertedStream(t, format, dto.ChannelOtherSettings{}, convertedText, convertedTool, forwarded, "[DONE]")
			require.NotNil(t, info.Generation.Usage)
			assert.Equal(t, tokenkit.Estimate("gemini-4-hydrogen", `The total is 42.read_file{"path":`), info.Generation.Usage.CompletionTokens)
		})
	}
}
