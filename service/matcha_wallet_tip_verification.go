package service

import (
	"encoding/json"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// Fork (抹茶公益站): the second confirmation of a tip. The proof is bound to
// author, amount, pet and idempotency key, so it opens this one tip and
// nothing else.
const VerificationScopeWalletTip = "wallet.tip"

// WalletTipVerificationContext is the "context" of POST /api/verify for a tip.
type WalletTipVerificationContext struct {
	Payee          string `json:"payee"`
	Quota          int64  `json:"quota"`
	PetId          string `json:"pet_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

func init() {
	// No personal access token can confirm a tip.
	accessTokenVerificationScopes[VerificationScopeWalletTip] = ""
}

func walletTipVerificationContext(raw json.RawMessage, fields int) (WalletTipVerificationContext, bool) {
	var context WalletTipVerificationContext
	ok := fields == 4 && common.Unmarshal(raw, &context) == nil &&
		model.ValidMatchaPublicId(context.Payee) && model.ValidMatchaPetId(context.PetId) &&
		context.Quota > 0 && context.Quota <= model.WalletTransferMaxQuota &&
		model.ValidWalletTransferKey(context.IdempotencyKey)
	return context, ok
}

// walletTipVerificationMethods asks for an enrolled second factor, otherwise
// the password if the site takes passwords, otherwise a linked sign-in provider.
func walletTipVerificationMethods(enrolled []string, state model.UserVerificationState) []string {
	switch {
	case len(enrolled) > 0:
		return enrolled
	case state.HasPassword && common.PasswordLoginEnabled:
		return []string{VerificationMethodPassword}
	default:
		return []string{VerificationMethodOAuth}
	}
}
