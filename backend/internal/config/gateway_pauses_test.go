package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGatewayPausesObservationsDoNotPauseFeature(t *testing.T) {
	pauses := &GatewayPauses{}
	target := PauseTarget{Feature: "cache", AccountID: 42, Host: "https://relay.example", Model: "gpt-5.4"}

	pauses.Observe(target, "not_rejected")
	require.False(t, pauses.Active(target))
	rows := pauses.Snapshot()
	require.Len(t, rows, 1)
	require.Equal(t, "not_rejected", rows[0].Status)
	require.Equal(t, target, rows[0].PauseTarget)

	pauses.Record(target, time.Now().Add(time.Minute))
	require.True(t, pauses.Active(target))
	require.Equal(t, "fallback", pauses.Snapshot()[0].Status)
}

func TestGatewayPausesSnapshotOmitsExpiredObservations(t *testing.T) {
	pauses := &GatewayPauses{}
	target := PauseTarget{Feature: "gzip", AccountID: 9, Host: "https://relay.example"}
	pauses.Record(target, time.Now().Add(-time.Second))
	require.False(t, pauses.Active(target))
	require.Empty(t, pauses.Snapshot())
}
