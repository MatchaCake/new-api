package operation_setting

import "github.com/QuantumNous/new-api/setting/config"

// Fork (抹茶公益站): per-request limits on the URLs the site downloads on a
// user's behalf (image_url, file_data, input_image, … given as URLs). The size
// of each single file stays MAX_FILE_DOWNLOAD_MB. Stored as
// matcha_url_fetch.<field>; change with PUT /api/option/. 0 means unlimited.
type MatchaURLFetchSetting struct {
	MaxURLsPerRequest   int `json:"max_urls_per_request"`
	TotalTimeoutSeconds int `json:"total_timeout_seconds"`
	TotalMBPerRequest   int `json:"total_mb_per_request"`
}

var matchaURLFetchSetting = MatchaURLFetchSetting{
	MaxURLsPerRequest:   20,
	TotalTimeoutSeconds: 60,
	TotalMBPerRequest:   64,
}

func init() {
	config.GlobalConfig.Register("matcha_url_fetch", &matchaURLFetchSetting)
}

// GetMatchaURLFetchSetting returns a copy of the current options.
func GetMatchaURLFetchSetting() MatchaURLFetchSetting {
	return matchaURLFetchSetting
}
