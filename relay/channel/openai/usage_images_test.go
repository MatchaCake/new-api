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

// The replies below follow a web chat bridge that returns a generated image
// inline as a markdown base64 data URL and counts only the text around it in
// its usage (here 18 completion tokens for one image).
const (
	bridgeImageModel   = "gemini/gemini-image"
	bridgeImagePayload = "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8UHR8eHR8="
	bridgeImageUsage   = `{"completion_tokens":18,"prompt_tokens":33,"reasoning_tokens":281,"total_tokens":51}`
	perImageTokens     = 1120
)

func imageSettings(models ...string) dto.ChannelOtherSettings {
	m := map[string]int{}
	for _, name := range models {
		m[name] = perImageTokens
	}
	return dto.ChannelOtherSettings{UsageImageOutputTokens: m}
}

func bridgeImageMarkdown() string {
	return "![image](data:image/jpeg;base64," + bridgeImagePayload + ")"
}

func bridgeImageStream(contentChunks []string, usage string) string {
	frames := []string{
		`data: {"choices":[{"delta":{"role":"assistant"},"finish_reason":null,"index":0}],"created":1797680000,"id":"chatcmpl-7917bc1e8d56","model":"gemini-image","object":"chat.completion.chunk"}`,
		`data: {"choices":[{"delta":{"reasoning_content":"Planning a watercolor cat"},"finish_reason":null,"index":0}],"created":1797680000,"id":"chatcmpl-7917bc1e8d56","model":"gemini-image","object":"chat.completion.chunk"}`,
	}
	for _, content := range contentChunks {
		b, _ := common.Marshal(content)
		frames = append(frames, `data: {"choices":[{"delta":{"content":`+string(b)+`},"finish_reason":null,"index":0}],"created":1797680000,"id":"chatcmpl-7917bc1e8d56","model":"gemini-image","object":"chat.completion.chunk"}`)
	}
	frames = append(frames,
		`data: {"choices":[{"delta":{},"finish_reason":"stop","index":0}],"created":1797680000,"id":"chatcmpl-7917bc1e8d56","model":"gemini-image","object":"chat.completion.chunk"}`,
		`data: {"choices":[],"created":1797680000,"id":"chatcmpl-7917bc1e8d56","model":"gemini-image","object":"chat.completion.chunk","usage":`+usage+`}`,
		`data: [DONE]`,
		``,
	)
	return strings.Join(frames, "\n\n")
}

func newImageUsageStream(t *testing.T, format types.RelayFormat, model string, settings dto.ChannelOtherSettings) (*gin.Context, *httptest.ResponseRecorder, *relaycommon.RelayInfo) {
	t.Helper()
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(string(constant.ContextKeyOriginalModel), model) // as the distributor sets it
	stream := true
	var info *relaycommon.RelayInfo
	var err error
	if format == types.RelayFormatClaude {
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info, err = relaycommon.GenRelayInfo(c, types.RelayFormatClaude, &dto.ClaudeRequest{Model: model, Stream: &stream}, nil)
	} else {
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info, err = relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: model, Stream: &stream}, nil)
	}
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{
		UpstreamModelName:    strings.TrimPrefix(model, "gemini/"),
		ChannelOtherSettings: settings,
	}
	info.ShouldIncludeUsage = true
	info.DisablePing = true
	return c, recorder, info
}

func runImageUsageStream(t *testing.T, format types.RelayFormat, model string, settings dto.ChannelOtherSettings, body string) (*dto.Usage, string) {
	t.Helper()
	c, recorder, info := newImageUsageStream(t, format, model, settings)
	usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assertSettledCompletionTokens(t, info, usage)
	return usage, recorder.Body.String()
}

func lastStreamUsage(t *testing.T, out string) *dto.Usage {
	t.Helper()
	var last dto.ChatCompletionsStreamResponse
	for frame := range strings.SplitSeq(out, "\n\n") {
		if strings.Contains(frame, `"usage"`) {
			require.NoError(t, common.UnmarshalJsonStr(strings.TrimPrefix(frame, "data: "), &last))
		}
	}
	require.NotNil(t, last.Usage)
	return last.Usage
}

func TestOaiStreamHandler_UsageImageOutputTokensAddsPerImage(t *testing.T) {
	body := bridgeImageStream([]string{"<StyleElicitation />\n\n" + bridgeImageMarkdown()}, bridgeImageUsage)

	usage, out := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 33, usage.PromptTokens, "prompt tokens stay as reported")
	assert.Equal(t, 18+perImageTokens, usage.CompletionTokens)
	assert.Equal(t, 51+perImageTokens, usage.TotalTokens)

	// The client sees the billed figures; the rest of the upstream usage is kept.
	sent := lastStreamUsage(t, out)
	assert.Equal(t, 18+perImageTokens, sent.CompletionTokens)
	assert.Equal(t, 51+perImageTokens, sent.TotalTokens)
	assert.Contains(t, out, `"reasoning_tokens":281`)
	assert.Equal(t, 1, strings.Count(out, `"usage"`))
	assert.Contains(t, out, bridgeImagePayload, "the image itself is forwarded unchanged")
}

func TestOaiStreamHandler_UsageImageOutputTokensCountsImageSplitAcrossChunks(t *testing.T) {
	md := "Here are two.\n\n" + bridgeImageMarkdown() + "\n\n" + bridgeImageMarkdown()
	cut1 := strings.Index(md, "data:ima") + len("data:ima")
	cut2 := strings.LastIndex(md, ";base") + len(";base")
	body := bridgeImageStream([]string{md[:cut1], md[cut1:cut2], md[cut2:]}, bridgeImageUsage)

	usage, _ := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 18+2*perImageTokens, usage.CompletionTokens)
	assert.Equal(t, 51+2*perImageTokens, usage.TotalTokens)
}

func TestOaiStreamHandler_UsageImageOutputTokensOffKeepsReportedUsage(t *testing.T) {
	body := bridgeImageStream([]string{bridgeImageMarkdown()}, bridgeImageUsage)

	for name, settings := range map[string]dto.ChannelOtherSettings{
		"no setting":         {},
		"other model listed": imageSettings("gemini/gemini-gif"),
		"zero":               {UsageImageOutputTokens: map[string]int{bridgeImageModel: 0}},
		"negative":           {UsageImageOutputTokens: map[string]int{bridgeImageModel: -5}},
	} {
		t.Run(name, func(t *testing.T) {
			usage, out := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, settings, body)
			assert.Equal(t, 18, usage.CompletionTokens)
			assert.Equal(t, 51, usage.TotalTokens)
			assert.Contains(t, out, `"usage":`+bridgeImageUsage)
		})
	}
}

func TestOaiStreamHandler_UsageImageOutputTokensLeavesUnlistedModelAlone(t *testing.T) {
	// A chat model on the same channel that happens to return an image.
	body := strings.ReplaceAll(bridgeImageStream([]string{bridgeImageMarkdown()}, bridgeImageUsage), `"gemini-image"`, `"gemini-4-neon"`)

	usage, out := runImageUsageStream(t, types.RelayFormatOpenAI, "gemini/gemini-4-neon", imageSettings(bridgeImageModel, "gemini/gemini-gif"), body)
	assert.Equal(t, 18, usage.CompletionTokens)
	assert.Contains(t, out, `"usage":`+bridgeImageUsage)
}

func TestOaiStreamHandler_UsageImageOutputTokensIgnoresTextAndLinkedImages(t *testing.T) {
	// A refusal, a linked web image and the bridge's token-count placeholder are not generated images.
	text := "I can't draw that. A similar photo: [![cat](https://example.com/cat.jpg)](https://example.com/page) " +
		"(data:image/png;base64,<omitted>)"
	body := bridgeImageStream([]string{text}, `{"completion_tokens":40,"prompt_tokens":33,"total_tokens":73}`)

	usage, _ := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 40, usage.CompletionTokens)
	assert.Equal(t, 73, usage.TotalTokens)
}

func TestOaiStreamHandler_UsageImageOutputTokensIgnoresReasoning(t *testing.T) {
	body := strings.Replace(bridgeImageStream([]string{"Done."}, bridgeImageUsage),
		`"reasoning_content":"Planning a watercolor cat"`, `"reasoning_content":"I will embed data:image/png;base64,iVBORw0KGgo here"`, 1)

	usage, _ := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 18, usage.CompletionTokens)
}

// bridgeImageCut is what is left of an image reply when the upstream stops
// after the given content: no finish, no usage and no [DONE].
func bridgeImageCut(contentChunks ...string) string {
	cut, _, _ := strings.Cut(bridgeImageStream(contentChunks, `null`), `data: {"choices":[{"delta":{},"finish_reason":"stop"`)
	return cut
}

// Without upstream usage the reply text is counted here. An image in it is not
// text: it costs what the channel sets per image, and nothing if that is unset.
func TestOaiStreamHandler_UsageImageOutputTokensInLocalEstimate(t *testing.T) {
	const around = "Planning a watercolor catHere you go.\n\n![image]("
	md := "Here you go.\n\n" + bridgeImageMarkdown()
	head := strings.Index(md, "data:ima") + len("data:ima")
	payload := strings.Index(md, bridgeImagePayload)
	noUsage := strings.Replace(bridgeImageStream([]string{md}, `null`), `,"usage":null`, ``, 1)

	for _, tc := range []struct {
		name, body, text string
		images           int
	}{
		{"complete reply without usage", noUsage, around + ")", 1},
		{"cut after the image", bridgeImageCut(md), around + ")", 1},
		{"cut inside the image", bridgeImageCut(md[:payload+40]), around, 1},
		{"image split over chunks, cut inside", bridgeImageCut(md[:head], md[head:payload+3], md[payload+3:payload+40]), around, 1},
		{"cut before the first image byte", bridgeImageCut(md[:payload]), around + "data:image/jpeg;base64,", 0},
		{"two images", bridgeImageCut(md, bridgeImageMarkdown()), around + ")![image]()", 2},
		{"text only", bridgeImageCut("Here you go."), "Planning a watercolor catHere you go.", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := tokenkit.Estimate("gemini-image", tc.text)
			require.Positive(t, text)

			unset, _ := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, dto.ChannelOtherSettings{}, tc.body)
			assert.Equal(t, text, unset.CompletionTokens)

			set, out := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, imageSettings(bridgeImageModel), tc.body)
			assert.Equal(t, text+tc.images*perImageTokens, set.CompletionTokens)
			assert.Equal(t, set.PromptTokens+set.CompletionTokens, set.TotalTokens)
			assert.Equal(t, set.CompletionTokens, lastStreamUsage(t, out).CompletionTokens, "the client is told the same")
		})
	}
}

// A gateway that passes on another gateway's usage without an output count has
// the output estimated for settlement, from the same text.
func TestOaiStreamHandler_ForwardedUsageEstimateLeavesOutImages(t *testing.T) {
	const forwarded = `{"prompt_tokens":33,"completion_tokens":0,"total_tokens":33,"billing_usage":{"source":"oai_chat","semantic":"openai","openai_usage":{"prompt_tokens":33,"completion_tokens":0,"total_tokens":33}}}`
	want := tokenkit.Estimate("gemini-image", "Planning a watercolor cat![image]()")
	for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude} {
		t.Run(string(format), func(t *testing.T) {
			c, _, info := newImageUsageStream(t, format, bridgeImageModel, dto.ChannelOtherSettings{})
			body := bridgeImageStream([]string{bridgeImageMarkdown()}, forwarded)
			_, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
			require.Nil(t, apiErr)
			require.NotNil(t, info.Generation.Usage)
			assert.Equal(t, want, info.Generation.Usage.CompletionTokens)
		})
	}
}

func TestOaiStreamHandler_UsageImageOutputTokensClaudeFormat(t *testing.T) {
	body := bridgeImageStream([]string{bridgeImageMarkdown()}, bridgeImageUsage)

	usage, out := runImageUsageStream(t, types.RelayFormatClaude, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 33, usage.PromptTokens)
	assert.Equal(t, 18+perImageTokens, usage.CompletionTokens)
	assert.Contains(t, out, `"output_tokens":`+itoa(18+perImageTokens))
}

func TestOaiStreamHandler_UsageImageOutputTokensWithToolCallSetting(t *testing.T) {
	// Both channel settings on, as on the web chat bridge channel: an image
	// reply gets the image tokens only, a tool call reply the tool call tokens only.
	settings := imageSettings(bridgeImageModel)
	settings.UsageOmitsToolCalls = true

	usage, _ := runImageUsageStream(t, types.RelayFormatOpenAI, bridgeImageModel, settings, bridgeImageStream([]string{bridgeImageMarkdown()}, bridgeImageUsage))
	assert.Equal(t, 18+perImageTokens, usage.CompletionTokens)

	toolBody := bridgeToolCallStream(`{"completion_tokens":0,"prompt_tokens":3438,"reasoning_tokens":7,"total_tokens":3438}`)
	settings.UsageImageOutputTokens["gemini/gemini-4-hydrogen"] = perImageTokens
	usage, _ = runImageUsageStream(t, types.RelayFormatOpenAI, "gemini/gemini-4-hydrogen", settings, toolBody)
	assert.Equal(t, expectedBridgeToolTokens(1, bridgeToolName+bridgeToolArgs), usage.CompletionTokens)
}

func runImageUsageNonStream(t *testing.T, model string, settings dto.ChannelOtherSettings, body string) (*dto.Usage, string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(string(constant.ContextKeyOriginalModel), model) // as the distributor sets it
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: model}, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{
		UpstreamModelName:    strings.TrimPrefix(model, "gemini/"),
		ChannelOtherSettings: settings,
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	usage, apiErr := OpenaiHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assertSettledCompletionTokens(t, info, usage)
	return usage, recorder.Body.String()
}

func bridgeNonStreamImage(content string, usage string) string {
	b, _ := common.Marshal(content)
	return `{"choices":[{"finish_reason":"stop","index":0,"message":{"content":` + string(b) + `,"reasoning_content":"Planning a watercolor cat","role":"assistant"}}],"created":1797680000,"id":"chatcmpl-7917bc1e8d56","model":"gemini-image","object":"chat.completion","usage":` + usage + `}`
}

func TestOpenaiHandler_UsageImageOutputTokensAddsPerImage(t *testing.T) {
	body := bridgeNonStreamImage("<StyleElicitation />\n\n"+bridgeImageMarkdown(), bridgeImageUsage)

	usage, out := runImageUsageNonStream(t, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 33, usage.PromptTokens)
	assert.Equal(t, 18+perImageTokens, usage.CompletionTokens)
	assert.Equal(t, 51+perImageTokens, usage.TotalTokens)
	assert.Contains(t, out, `"usage":{"completion_tokens":`+itoa(18+perImageTokens)+`,"prompt_tokens":33,"reasoning_tokens":281,"total_tokens":`+itoa(51+perImageTokens)+`}`)
	assert.Contains(t, out, bridgeImagePayload)
}

func TestOpenaiHandler_UsageImageOutputTokensCountsEveryImage(t *testing.T) {
	gif := strings.Replace(bridgeImageMarkdown(), "image/jpeg", "image/gif", 1)
	body := bridgeNonStreamImage(bridgeImageMarkdown()+"\n\n"+gif, `{"completion_tokens":13,"prompt_tokens":17,"total_tokens":30}`)

	usage, _ := runImageUsageNonStream(t, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 13+2*perImageTokens, usage.CompletionTokens)
	assert.Equal(t, 30+2*perImageTokens, usage.TotalTokens)
}

func TestOpenaiHandler_UsageImageOutputTokensOffKeepsReportedUsage(t *testing.T) {
	body := bridgeNonStreamImage(bridgeImageMarkdown(), bridgeImageUsage)

	usage, out := runImageUsageNonStream(t, bridgeImageModel, imageSettings("gemini/gemini-gif"), body)
	assert.Equal(t, 18, usage.CompletionTokens)
	assert.Equal(t, body, out)

	usage, out = runImageUsageNonStream(t, bridgeImageModel, dto.ChannelOtherSettings{}, body)
	assert.Equal(t, 18, usage.CompletionTokens)
	assert.Equal(t, body, out)
}

func TestOpenaiHandler_UsageImageOutputTokensTextReplyUnchanged(t *testing.T) {
	body := bridgeNonStreamImage("Which style would you like, watercolor or oil?", `{"completion_tokens":11,"prompt_tokens":17,"total_tokens":28}`)

	usage, out := runImageUsageNonStream(t, bridgeImageModel, imageSettings(bridgeImageModel), body)
	assert.Equal(t, 11, usage.CompletionTokens)
	assert.Equal(t, body, out)
}

func TestChannelOtherSettingsUsageImageOutputTokensJSON(t *testing.T) {
	var s dto.ChannelOtherSettings
	require.NoError(t, common.UnmarshalJsonStr(`{"usage_omits_tool_calls":true,"usage_image_output_tokens":{"gemini/gemini-image":1120,"gemini/gemini-gif":1120}}`, &s))
	assert.True(t, s.UsageOmitsToolCalls)
	assert.Equal(t, map[string]int{"gemini/gemini-image": 1120, "gemini/gemini-gif": 1120}, s.UsageImageOutputTokens)

	b, err := common.Marshal(dto.ChannelOtherSettings{})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "usage_image_output_tokens", "unset is omitted so existing settings JSON is unchanged")
}

func TestOmittedImageTokens(t *testing.T) {
	assert.Equal(t, 0, omittedImageTokens(bridgeImageMarkdown(), 0))
	assert.Equal(t, 0, omittedImageTokens("no images here", perImageTokens))
	assert.Equal(t, 0, omittedImageTokens("data:image/png;base64,<omitted>", perImageTokens))
	assert.Equal(t, 0, omittedImageTokens("[audio](data:audio/mpeg;base64,SUQz)", perImageTokens))
	assert.Equal(t, perImageTokens, omittedImageTokens("![image](data:image/png;base64,iVBORw0KGgo=)", perImageTokens))
	assert.Equal(t, 3*7, omittedImageTokens("data:image/webp;base64,UklG data:image/svg+xml;base64,PHN2 data:image/x-icon;base64,AAAB", 7))
}

func TestWithoutInlineImages(t *testing.T) {
	for text, want := range map[string]string{
		"no images here":                                   "no images here",
		"a ![x](data:image/png;base64,iVBORw0KGgo=) b":      "a ![x]() b",
		"a data:image/png;base64,iVBO/+w":                   "a ",
		"data:image/gif;base64,R0lG data:image/webp;base64,U-_l.": " .",
		"(data:image/png;base64,<omitted>)":                 "(data:image/png;base64,<omitted>)",
		"[audio](data:audio/mpeg;base64,SUQz)":              "[audio](data:audio/mpeg;base64,SUQz)",
		"https://example.com/data:image/cat.png":            "https://example.com/data:image/cat.png",
	} {
		assert.Equal(t, want, withoutInlineImages(text))
	}
}
