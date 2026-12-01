package operation_setting

import "github.com/QuantumNous/new-api/setting/config"

// Fork (抹茶公益站): what a streamed, token-billed image request is charged when
// its stream carried no usage. Stored as matcha_image_stream_usage.<field>;
// change with PUT /api/option/.
type MatchaImageStreamUsageSetting struct {
	// Enabled estimates the usage instead of billing one token.
	Enabled bool `json:"enabled"`
	// FallbackCompletionTokensPerImage is used when the site has too few
	// non-stream logs of the model to take a typical usage from.
	FallbackCompletionTokensPerImage int `json:"fallback_completion_tokens_per_image"`
}

var matchaImageStreamUsageSetting = MatchaImageStreamUsageSetting{
	Enabled:                          true,
	FallbackCompletionTokensPerImage: 1500,
}

func init() {
	config.GlobalConfig.Register("matcha_image_stream_usage", &matchaImageStreamUsageSetting)
}

// GetMatchaImageStreamUsageSetting returns a copy of the current options.
func GetMatchaImageStreamUsageSetting() MatchaImageStreamUsageSetting {
	return matchaImageStreamUsageSetting
}
