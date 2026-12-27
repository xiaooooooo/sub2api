package config

import "github.com/spf13/viper"

// PromptCacheConfig controls API-key prompt reuse. Durations are seconds unless marked MS.
type PromptCacheConfig struct {
	Enabled         bool   `mapstructure:"enabled"`
	DomainRouting   bool   `mapstructure:"domain_routing"`
	ModelPinning    bool   `mapstructure:"model_pinning"`
	ToolsSort       bool   `mapstructure:"tools_sort"`
	StickyTTL       int    `mapstructure:"sticky_ttl"`
	AnthropicAuto   bool   `mapstructure:"anthropic_auto"`
	MinTokens       int    `mapstructure:"min_tokens"`
	AnthropicTTL    string `mapstructure:"anthropic_ttl"`
	OpenAIAuto      bool   `mapstructure:"openai_auto"`
	Overflow        bool   `mapstructure:"overflow"`
	CircuitFailures int    `mapstructure:"circuit_failures"`
	ColdAnchor      bool   `mapstructure:"cold_anchor"`
	ColdWait        bool   `mapstructure:"cold_wait"`
	ColdWaitMaxMS   int    `mapstructure:"cold_wait_max_ms"`
	Metrics         bool   `mapstructure:"metrics"`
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
