package openai

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// collectConvertedReply gathers the text and tool calls of one stream chunk for
// the local estimate that stands in for a usage the upstream never sent, such
// as when the client leaves halfway. processTokenData does it by relay mode,
// which is not a chat mode for Claude and Gemini clients, although the chunks
// converted for them are the same. The estimate must not depend on that.
func collectConvertedReply(info *relaycommon.RelayInfo, data string, reply *strings.Builder, toolCount *int) {
	if info.RelayFormat != types.RelayFormatClaude && info.RelayFormat != types.RelayFormatGemini {
		return
	}
	if info.RelayMode == relayconstant.RelayModeChatCompletions || info.RelayMode == relayconstant.RelayModeCompletions {
		return // processTokenData has it
	}
	var chunk dto.ChatCompletionsStreamResponse
	if common.UnmarshalJsonStr(data, &chunk) == nil {
		_ = ProcessStreamResponse(chunk, reply, toolCount)
	}
}
