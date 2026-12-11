package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMatchaDeskSandboxCannotQualify(t *testing.T) {
	require.Zero(t, matchaDeskLivePaymentAmount(false, "1200", 100))
	require.Equal(t, 12.0, matchaDeskLivePaymentAmount(true, "1200", 100))
	require.Zero(t, matchaDeskPancakePaidAmount("12", "test", []byte(`{"data":{"paymentStatus":"succeeded"}}`)))
	require.Zero(t, matchaDeskPancakePaidAmount("12", "prod", []byte(`{"data":{"paymentStatus":"failed"}}`)))
	require.Equal(t, 12.0, matchaDeskPancakePaidAmount("12", "prod", []byte(`{"data":{"paymentStatus":"succeeded"}}`)))
}
