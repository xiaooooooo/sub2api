package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProbeUpstreamCompatibilityIsDisabled(t *testing.T) {
	result, err := new(AccountTestService).ProbeUpstreamCompatibility(context.Background(), 1, "org/Model", true)
	require.ErrorContains(t, err, "active upstream compatibility probes are disabled")
	require.Nil(t, result)
}
