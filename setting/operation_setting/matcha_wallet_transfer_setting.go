package operation_setting

import (
	"strings"

	"github.com/QuantumNous/new-api/setting/config"
)

// Fork (抹茶公益站): wallet transfer-out. A signed-in user moves part of the
// wallet balance they paid for to an allow-listed partner service (today only
// the Matcha Camera points ledger). Options are stored as
// matcha_wallet_transfer.<field> and changed with PUT /api/option/. The
// exchange rate is not a site option: the site only debits quota, the
// destination decides what it is worth.

// MatchaWalletTransferSetting holds the transfer-out options.
type MatchaWalletTransferSetting struct {
	Enabled bool `json:"enabled"`
	// DailyLimit caps what one account may transfer per day (Asia/Shanghai
	// midnight), in whole USD of quota.
	DailyLimit int `json:"daily_limit"`
	// Destinations is a comma-separated allow list of destination names.
	Destinations string `json:"destinations"`
}

// MatchaWalletTransferDestinationCamera is the only destination the fork
// knows about.
const MatchaWalletTransferDestinationCamera = "matcha-camera"

// matchaWalletTransferMaxDailyLimit bounds the daily limit so a typo cannot
// open a large hole.
const matchaWalletTransferMaxDailyLimit = 1000

var matchaWalletTransferSetting = MatchaWalletTransferSetting{
	Enabled:      false,
	DailyLimit:   50,
	Destinations: MatchaWalletTransferDestinationCamera,
}

func init() {
	config.GlobalConfig.Register("matcha_wallet_transfer", &matchaWalletTransferSetting)
}

// GetMatchaWalletTransferSetting returns a copy of the current options.
func GetMatchaWalletTransferSetting() MatchaWalletTransferSetting {
	return matchaWalletTransferSetting
}

// Active reports whether transfers are switched on with a usable
// configuration. An invalid configuration counts as switched off.
func (s MatchaWalletTransferSetting) Active() bool {
	return s.Enabled &&
		s.DailyLimit >= 1 && s.DailyLimit <= matchaWalletTransferMaxDailyLimit &&
		len(s.destinationList()) > 0
}

// AllowsDestination reports whether name is on the allow list. Only names the
// fork knows about can ever be allowed.
func (s MatchaWalletTransferSetting) AllowsDestination(name string) bool {
	if name != MatchaWalletTransferDestinationCamera {
		return false
	}
	for _, d := range s.destinationList() {
		if d == name {
			return true
		}
	}
	return false
}

func (s MatchaWalletTransferSetting) destinationList() []string {
	var out []string
	for _, d := range strings.Split(s.Destinations, ",") {
		if d = strings.TrimSpace(d); d == MatchaWalletTransferDestinationCamera {
			out = append(out, d)
		}
	}
	return out
}
