package relay

// Fork-only (抹茶公益站): a streamed image request billed by tokens whose stream
// carried no usage (the client left after the last preview, the upstream
// stream failed, or the upstream simply sent none) used to be billed as one
// prompt token. It is now billed at the typical usage of the same model, read
// from its latest non-stream consume logs (which always carry the upstream's
// real usage):
//
//   - completion: the 90th percentile per request, scaled by the billed image
//     count, and never below
//     matcha_image_stream_usage.fallback_completion_tokens_per_image per image
//     (also used alone when there are too few logs);
//   - prompt: the average, and never below the request's own estimate.
//
// The percentile and the floor keep a user from pulling the estimate down by
// first paying for many cheap non-stream images. Prices and ratios are
// untouched; the consume log says the usage was estimated.
//
// Requests with usage, non-stream requests and per-image priced models
// (UsePrice) are left exactly as they were.

import (
	"math"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const (
	imageUsageSampleSize = 50
	imageUsageMinSamples = 5
)

// MatchaEstimatedImageUsageNote marks the consume log of an estimated request.
const MatchaEstimatedImageUsageNote = "用量为估算（流式出图没有返回用量）/ Usage estimated: the image stream returned no usage"

// matchaEstimateMissingImageUsage fills in usage for a streamed, token-billed
// image request that has none and reports whether it did.
func matchaEstimateMissingImageUsage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, imageCount int) bool {
	setting := operation_setting.GetMatchaImageStreamUsageSetting()
	if !setting.Enabled || !info.IsStream || info.PriceData.UsePrice ||
		usage.TotalTokens != 0 || usage.PromptTokens != 0 || usage.CompletionTokens != 0 {
		return false
	}
	imageCount = max(imageCount, 1)
	modelName := info.GetBillingModelName()

	var samples []struct {
		PromptTokens     int
		CompletionTokens int
	}
	err := model.LOG_DB.Model(&model.Log{}).
		Select("prompt_tokens, completion_tokens").
		Where("type = ? AND model_name = ? AND is_stream = ? AND completion_tokens > 0", model.LogTypeConsume, modelName, false).
		Order("id DESC").Limit(imageUsageSampleSize).
		Find(&samples).Error
	if err != nil {
		logger.LogWarn(c, common.LogText("reading typical image usage of %s failed: %s", modelName, err.Error()))
	}

	prompt := max(info.GetEstimatePromptTokens(), 1)
	completionPerImage := max(setting.FallbackCompletionTokensPerImage, 1)
	if err == nil && len(samples) >= imageUsageMinSamples {
		var promptSum int64
		completions := make([]int, 0, len(samples))
		for _, sample := range samples {
			promptSum += int64(sample.PromptTokens)
			completions = append(completions, sample.CompletionTokens)
		}
		slices.Sort(completions)
		p90 := completions[(len(completions)*9+9)/10-1] // nearest rank
		prompt = max(prompt, int(promptSum/int64(len(samples))))
		completionPerImage = max(completionPerImage, p90)
	}
	completion := int(min(int64(completionPerImage)*int64(imageCount), math.MaxInt32))

	usage.PromptTokens = prompt
	usage.CompletionTokens = completion
	usage.TotalTokens = int(min(int64(prompt)+int64(completion), math.MaxInt32))
	logger.LogWarn(c, common.LogText("image stream of %s returned no usage; billing an estimated %d prompt + %d completion tokens (%d samples)",
		modelName, prompt, completion, len(samples)))
	return true
}
