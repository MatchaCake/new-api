package openai

import (
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// dataURLImagePattern matches the start of a base64 image data URL with at
// least one byte of payload, which is how a web chat bridge puts a generated
// image into the reply text (for example ![image](data:image/png;base64,...)).
// Linked images (https URLs, such as web search thumbnails) do not match.
var dataURLImagePattern = regexp.MustCompile(`data:image/[-\w.+]+;base64,[A-Za-z0-9+/]`)

const base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=-_"

// imageOutputTokensPerImage returns the completion tokens one returned image
// is billed as for the requested model on this channel, or 0 when the channel
// does not set it (dto.ChannelOtherSettings.UsageImageOutputTokens).
func imageOutputTokensPerImage(info *relaycommon.RelayInfo) int {
	if info == nil || info.ChannelMeta == nil {
		return 0
	}
	n := info.ChannelOtherSettings.UsageImageOutputTokens[info.OriginModelName]
	if n < 0 {
		return 0
	}
	return n
}

// omittedImageTokens returns perImage tokens for every base64 data URL image
// in the reply text.
func omittedImageTokens(text string, perImage int) int {
	if perImage <= 0 || !strings.Contains(text, "data:image/") {
		return 0
	}
	return len(dataURLImagePattern.FindAllStringIndex(text, -1)) * perImage
}

// withoutInlineImages cuts every base64 image data URL out of the reply text,
// including one whose data stopped partway. Counted as text, the bytes of one
// image come to hundreds of thousands of tokens.
func withoutInlineImages(text string) string {
	if !strings.Contains(text, "data:image/") {
		return text
	}
	var kept strings.Builder
	for {
		image := dataURLImagePattern.FindStringIndex(text)
		if image == nil {
			kept.WriteString(text)
			return kept.String()
		}
		kept.WriteString(text[:image[0]])
		text = strings.TrimLeft(text[image[1]:], base64Alphabet)
	}
}

// appendStreamContent appends the reply text carried by one chat completion
// stream chunk.
func appendStreamContent(data string, b *strings.Builder) {
	var chunk dto.ChatCompletionsStreamResponse
	if common.UnmarshalJsonStr(data, &chunk) != nil {
		return
	}
	for _, choice := range chunk.Choices {
		b.WriteString(choice.Delta.GetContentString())
	}
}
