package config

import (
	"fmt"
	"net/netip"
	"strings"

	"golang.org/x/net/idna"
)

type OpenAITransportPolicy struct {
	HTTP2  bool
	Shards int
}

// OpenAITransportPolicies parses YAML lists and GATEWAY_OPENAI_TRANSPORT_HOSTS.
// Example: relay.example.com=http2/2,legacy.example.com=http1
func (g *GatewayConfig) OpenAITransportPolicies() (map[string]OpenAITransportPolicy, error) {
	policies := make(map[string]OpenAITransportPolicy, len(g.OpenAITransportHosts))
	for i, rule := range g.OpenAITransportHosts {
		host, mode, _ := strings.Cut(strings.ToLower(rule), "=")
		host = strings.TrimSpace(host)
		if !validOpenAITransportHost(host) {
			return nil, fmt.Errorf("gateway.openai_transport_hosts[%d]: expected an exact ASCII hostname or IP", i)
		}
		if _, exists := policies[host]; exists {
			return nil, fmt.Errorf("gateway.openai_transport_hosts[%d]: duplicate host", i)
		}
		policy := OpenAITransportPolicy{HTTP2: true, Shards: 1}
		switch strings.TrimSpace(mode) {
		case "http1":
			policy.HTTP2 = false
		case "http2", "http2/1":
		case "http2/2":
			policy.Shards = 2
		case "http2/4":
			policy.Shards = 4
		default:
			return nil, fmt.Errorf("gateway.openai_transport_hosts[%d]: expected http1, http2, http2/2 or http2/4", i)
		}
		policies[host] = policy
	}
	return policies, nil
}

func validOpenAITransportHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
	}
	ascii, err := idna.Lookup.ToASCII(host)
	return err == nil && ascii == host
}
