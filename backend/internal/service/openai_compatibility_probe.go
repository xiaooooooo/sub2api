package service

import (
	"context"
	"errors"
)

// UpstreamCompatibility is retained for response compatibility with older
// callers. Admin-side probing has been disabled in favor of real-traffic
// observations exposed through gateway tuning settings.
type UpstreamCompatibility struct {
	Host         string `json:"host"`
	Protocol     string `json:"protocol"`
	Baseline     string `json:"baseline"`
	Gzip         string `json:"gzip"`
	Continuation string `json:"continuation"`
}

func (s *AccountTestService) ProbeUpstreamCompatibility(context.Context, int64, string, bool) (*UpstreamCompatibility, error) {
	return nil, errors.New("active upstream compatibility probes are disabled; observe real user traffic instead")
}
