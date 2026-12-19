package openai

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/tokenkit"

	"github.com/MoeForge/moego/ojson"
)

// toolCallTokenOverhead is the per-call allowance for a tool call's id, type,
// and framing. The missing-usage fallback of the stream handler adds the same.
const toolCallTokenOverhead = 7

// appendStreamToolCallText appends the tool call names and argument fragments
// carried by one chat completion stream chunk.
func appendStreamToolCallText(data string, b *strings.Builder) {
	var chunk dto.ChatCompletionsStreamResponse
	if common.UnmarshalJsonStr(data, &chunk) != nil {
		return
	}
	for _, choice := range chunk.Choices {
		for _, tc := range choice.Delta.ToolCalls {
			b.WriteString(tc.Function.Name)
			b.WriteString(tc.Function.Arguments)
		}
	}
}

// omittedToolCallTokens estimates the completion tokens of calls tool calls
// whose names and arguments make up toolCallText, for an upstream that left
// them out of its usage (dto.ChannelOtherSettings.UsageOmitsToolCalls).
func omittedToolCallTokens(model string, toolCallText string, calls int) int {
	if calls <= 0 {
		return 0
	}
	return tokenkit.Count(model, toolCallText) + calls*toolCallTokenOverhead
}

// omittedResponseToolCallTokens is omittedToolCallTokens for the tool calls of
// a non-stream reply.
func omittedResponseToolCallTokens(model string, choices []dto.OpenAITextResponseChoice) int {
	var text strings.Builder
	calls := 0
	for _, choice := range choices {
		for _, tc := range choice.Message.ParseToolCalls() {
			text.WriteString(tc.Function.Name)
			text.WriteString(tc.Function.Arguments)
			calls++
		}
	}
	return omittedToolCallTokens(model, text.String(), calls)
}

// addCompletionTokens adds n tokens to the completion side of an
// upstream-reported usage. A total the upstream left at zero stays zero.
func addCompletionTokens(usage *dto.Usage, n int) {
	if usage == nil || n <= 0 {
		return
	}
	usage.CompletionTokens += n
	if usage.TotalTokens > 0 {
		usage.TotalTokens += n
	}
}

// setUsageTokens rewrites usage.completion_tokens (and a non-zero
// usage.total_tokens) in a raw response or stream chunk, leaving every other
// field as the upstream sent it, so the client sees the billed figures.
func setUsageTokens(raw string, usage *dto.Usage) string {
	patched, err := ojson.Set(raw, "usage.completion_tokens", usage.CompletionTokens)
	if err != nil {
		return raw
	}
	if usage.TotalTokens > 0 {
		if withTotal, err := ojson.Set(patched, "usage.total_tokens", usage.TotalTokens); err == nil {
			patched = withTotal
		}
	}
	return patched
}
