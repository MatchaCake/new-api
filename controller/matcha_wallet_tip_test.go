package controller

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
)

func TestMatchaWalletTipVoucherVectorsFromPets(t *testing.T) {
	v, keys := loadMatchaPetsVectors(t, "pets/vouchers.json")
	for _, tc := range v.Cases {
		_, err := model.VerifyWalletTipVoucher(tc.Token, keys, time.Unix(v.Now, 0))
		assert.Equal(t, tc.Valid, err == nil, tc.Name)
	}
}
