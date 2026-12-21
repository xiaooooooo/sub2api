package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

const gatewayTuningKey = "gateway_tuning_v1"

var ErrTuningChanged = errors.New("网关设置已更改，请刷新后重试")

type GatewayTuningSettings struct {
	Version  int64                 `json:"version"`
	Values   *config.GatewayTuning `json:"values"`
	Defaults *config.GatewayTuning `json:"defaults,omitempty"`
	Pauses   []config.GatewayPause `json:"pauses,omitempty"`
}

func (s *SettingService) LoadGatewayTuning(ctx context.Context) error {
	s.gatewayMu.Lock()
	defer s.gatewayMu.Unlock()
	values, err := s.settingRepo.GetMultiple(ctx, []string{gatewayTuningKey})
	if err != nil {
		return err
	}
	defaults := s.cfg.GatewayDefaults()
	stored := GatewayTuningSettings{Values: &defaults}
	if raw := values[gatewayTuningKey]; raw != "" {
		// Missing fields inherit startup defaults. Explicitly saved switches win.
		if err = json.Unmarshal([]byte(raw), &stored); err != nil {
			return err
		}
	}
	if stored.Values == nil {
		return errors.New("missing gateway settings")
	}
	if err = stored.Values.Validate(); err != nil {
		return err
	}
	s.gatewayVersion = stored.Version
	s.cfg.PublishTuning(*stored.Values)
	return nil
}

func (s *SettingService) GatewayTuning() GatewayTuningSettings {
	s.gatewayMu.Lock()
	defer s.gatewayMu.Unlock()
	defaults := s.cfg.GatewayDefaults()
	return GatewayTuningSettings{Version: s.gatewayVersion, Values: s.cfg.Tuning(), Defaults: &defaults, Pauses: s.cfg.GatewayPauses.Snapshot()}
}

// Publish only after the single settings row is durable.
func (s *SettingService) SaveGatewayTuning(ctx context.Context, version int64, values config.GatewayTuning) error {
	s.gatewayMu.Lock()
	defer s.gatewayMu.Unlock()
	if version != s.gatewayVersion {
		return ErrTuningChanged
	}
	next := time.Now().UnixMilli()
	if next <= version {
		next = version + 1
	}
	data, err := json.Marshal(GatewayTuningSettings{Version: next, Values: &values})
	if err != nil {
		return err
	}
	if err = s.settingRepo.Set(ctx, gatewayTuningKey, string(data)); err != nil {
		return err
	}
	s.cfg.PublishTuning(values)
	s.gatewayVersion = next
	return nil
}
