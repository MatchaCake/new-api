package openai

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// omittedUsage adds to a chat completion's usage what the channel's upstream
// returned but, by the channel's settings, left out of its reported usage.
// The handlers create it, show it every raw stream chunk, and call
// addToStream or addToResponse once, before the usage goes to the client.
//
// Settlement prefers the usage scanChatStream and decodeChatResponse recorded
// before any conversion (info.Generation.Usage) over the one the handler
// returns, so both get the added tokens: the first is billed, the second is
// what the client sees. The Claude stream converter in turn prefers the counts
// of the chunks it has already passed on, so those get them too.
type omittedUsage struct {
	info          *relaycommon.RelayInfo
	toolCalls     bool
	toolCallText  strings.Builder
	toolCallNames []string
	seenToolCalls map[string]struct{}
	imageTokens   int // for each returned image, 0 when they are not added
	content       strings.Builder
	uncounted     int // image tokens to add to a local estimate, see leaveOutImages
}

func newOmittedUsage(info *relaycommon.RelayInfo) *omittedUsage {
	return &omittedUsage{
		info:          info,
		toolCalls:     info.ChannelOtherSettings.UsageOmitsToolCalls,
		seenToolCalls: make(map[string]struct{}),
		imageTokens:   imageOutputTokensPerImage(info),
	}
}

// observeChunk notes what one stream chunk carries.
func (o *omittedUsage) observeChunk(data string) {
	if o.toolCalls {
		appendStreamToolCallText(data, &o.toolCallText)
		// Tells calls apart like the billing of priced tools does. What else
		// it records was already taken by scanChatStream, so it goes nowhere.
		observeStreamChoices(&relaycommon.RelayInfo{}, data, o.seenToolCalls, &o.toolCallNames)
	}
	if o.imageTokens > 0 {
		appendStreamContent(data, &o.content)
	}
}

func (o *omittedUsage) streamTokens() int {
	return omittedToolCallTokens(o.info.UpstreamModelName, o.toolCallText.String(), len(o.toolCallNames)) +
		omittedImageTokens(o.content.String(), o.imageTokens)
}

// addToStream adds the omitted tokens after the last chunk and returns that
// chunk, with the new counts if it is the one that carries the usage (frame).
// reported tells whether usage came from the upstream. If not, it is about to
// be replaced by a local estimate of everything the reply contained.
func (o *omittedUsage) addToStream(usage *dto.Usage, reported bool, frame string, lastChunk string) string {
	added := o.streamTokens()
	if added <= 0 {
		return lastChunk
	}
	if !reported {
		// An output count from an earlier chunk still wins over the estimate
		// at settlement, and it lacks the same tokens.
		if billed := o.info.Generation.Usage; billed != nil && billed.CompletionTokens > 0 {
			o.add(billed, added)
		}
		return lastChunk
	}
	o.add(usage, added)
	if frame == lastChunk {
		return setUsageTokens(lastChunk, usage)
	}
	return lastChunk
}

// leaveOutImages removes the images from the reply text a missing usage is
// estimated from. What the channel bills for them is kept in uncounted, for the
// handler to add to that estimate.
func (o *omittedUsage) leaveOutImages(reply *strings.Builder) {
	text := withoutInlineImages(reply.String())
	if len(text) == reply.Len() {
		return
	}
	reply.Reset()
	reply.WriteString(text)
	o.uncounted = omittedImageTokens(o.content.String(), o.imageTokens)
}

// addToResponse does the same for a non-stream reply and returns its body.
// estimated tells that the upstream reported no usage and a local count
// already took its place.
func (o *omittedUsage) addToResponse(response *dto.OpenAITextResponse, estimated bool, body []byte) []byte {
	if estimated {
		return body
	}
	added := 0
	if o.toolCalls {
		added += omittedResponseToolCallTokens(o.info.UpstreamModelName, response.Choices)
	}
	for _, choice := range response.Choices {
		added += omittedImageTokens(choice.Message.StringContent(), o.imageTokens)
	}
	if added <= 0 {
		return body
	}
	o.add(&response.Usage, added)
	return common.StringToByteSlice(setUsageTokens(string(body), &response.Usage))
}

func (o *omittedUsage) add(usage *dto.Usage, tokens int) {
	addCompletionTokens(usage, tokens)
	if billed := o.info.Generation.Usage; billed != usage {
		addCompletionTokens(billed, tokens)
	}
	if state := o.info.ClaudeConvertInfo; state != nil && state.Usage != nil && state.Usage.CompletionTokens > 0 {
		addCompletionTokens(state.Usage, tokens)
	}
}
