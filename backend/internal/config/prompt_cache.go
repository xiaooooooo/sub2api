package config

import (
	"fmt"

	"github.com/spf13/viper"
)

// PromptCacheConfig controls API-key prompt reuse. Durations are seconds unless marked MS.
type PromptCacheConfig struct {
	Enabled         bool   `mapstructure:"enabled" json:"enabled"`
	DomainRouting   bool   `mapstructure:"domain_routing" json:"domain_routing"`
	ModelPinning    bool   `mapstructure:"model_pinning" json:"model_pinning"`
	ToolsSort       bool   `mapstructure:"tools_sort" json:"tools_sort"`
	StickyTTL       int    `mapstructure:"sticky_ttl" json:"sticky_ttl"`
	AnthropicAuto   bool   `mapstructure:"anthropic_auto" json:"anthropic_auto"`
	MinTokens       int    `mapstructure:"min_tokens" json:"min_tokens"`
	AnthropicTTL    string `mapstructure:"anthropic_ttl" json:"anthropic_ttl"`
	OpenAIAuto      bool   `mapstructure:"openai_auto" json:"openai_auto"`
	Overflow        bool   `mapstructure:"overflow" json:"overflow"`
	CircuitFailures int    `mapstructure:"circuit_failures" json:"circuit_failures"`
	ColdAnchor      bool   `mapstructure:"cold_anchor" json:"cold_anchor"`
	ColdWait        bool   `mapstructure:"cold_wait" json:"cold_wait"`
	ColdWaitMaxMS   int    `mapstructure:"cold_wait_max_ms" json:"cold_wait_max_ms"`
	Metrics         bool   `mapstructure:"metrics" json:"metrics"`
}

func setPromptCacheDefaults() {
	viper.SetDefault("prompt_cache.enabled", false)
	viper.SetDefault("prompt_cache.domain_routing", true)
	viper.SetDefault("prompt_cache.model_pinning", true)
	viper.SetDefault("prompt_cache.tools_sort", true)
	viper.SetDefault("prompt_cache.sticky_ttl", 600)
	viper.SetDefault("prompt_cache.anthropic_auto", true)
	viper.SetDefault("prompt_cache.min_tokens", 1024)
	viper.SetDefault("prompt_cache.anthropic_ttl", "5m")
	viper.SetDefault("prompt_cache.openai_auto", true)
	viper.SetDefault("prompt_cache.overflow", true)
	viper.SetDefault("prompt_cache.circuit_failures", 3)
	viper.SetDefault("prompt_cache.cold_anchor", true)
	viper.SetDefault("prompt_cache.cold_wait", false)
	viper.SetDefault("prompt_cache.cold_wait_max_ms", 300)
	viper.SetDefault("prompt_cache.metrics", true)
}

func validatePromptCacheConfig(cfg PromptCacheConfig) error {
	if cfg.StickyTTL < 1 || cfg.StickyTTL > 86400 {
		return fmt.Errorf("prompt_cache.sticky_ttl: 1–86400")
	}
	if cfg.MinTokens < 1 || cfg.MinTokens > 1000000 {
		return fmt.Errorf("prompt_cache.min_tokens: 1–1000000")
	}
	if cfg.AnthropicTTL != "5m" && cfg.AnthropicTTL != "1h" {
		return fmt.Errorf("prompt_cache.anthropic_ttl: 5m / 1h")
	}
	if cfg.CircuitFailures < 1 || cfg.CircuitFailures > 100 {
		return fmt.Errorf("prompt_cache.circuit_failures: 1–100")
	}
	if cfg.ColdWaitMaxMS < 1 || cfg.ColdWaitMaxMS > 500 {
		return fmt.Errorf("prompt_cache.cold_wait_max_ms: 1–500")
	}
	return nil
}
