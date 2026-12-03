package builder

import (
	"strings"
	"testing"

	"easy_proxies/internal/config"
)

func TestBuildRejectsUnsupportedUTLSBeforeConstruction(t *testing.T) {
	const prefix = "vless://00000000-0000-4000-8000-000000000001@127.0.0.1:1?security=tls&type=ws&fp="
	valid := config.NodeConfig{Name: "valid", URI: prefix + "chrome"}
	invalid := config.NodeConfig{Name: "invalid", URI: prefix + strings.Repeat("a", 64), Source: config.NodeSourceSubscription}
	newConfig := func(nodes ...config.NodeConfig) *config.Config {
		return &config.Config{Mode: "pool", Listener: config.ListenerConfig{Address: "127.0.0.1", Port: 35400}, Nodes: nodes}
	}
	t.Run("subscription skips only the invalid node", func(t *testing.T) {
		opts, err := Build(newConfig(valid, invalid))
		if err != nil {
			t.Fatal(err)
		}
		foundValid := false
		for _, outbound := range opts.Outbounds {
			switch outbound.Tag {
			case valid.Name:
				foundValid = true
			case invalid.Name:
				t.Fatal("invalid fingerprint reached sing-box options")
			}
		}
		if !foundValid {
			t.Fatal("supported outbound was removed")
		}
	})
	t.Run("local reference rejects atomically without exposing input", func(t *testing.T) {
		local := invalid
		local.LocalSources = []config.LocalSourceRef{{ID: "local"}}
		_, err := Build(newConfig(valid, local))
		if err == nil || !strings.Contains(err.Error(), "configuration rejected") || strings.Contains(err.Error(), strings.Repeat("a", 64)) {
			t.Fatal("expected a redacted local source validation error")
		}
	})
	t.Run("invalid upstream is rejected without exposing input", func(t *testing.T) {
		cfg := newConfig(valid)
		cfg.UpstreamProxy = invalid.URI
		_, err := Build(cfg)
		if err == nil || !strings.Contains(err.Error(), "build upstream_proxy") || strings.Contains(err.Error(), strings.Repeat("a", 64)) {
			t.Fatal("expected a redacted upstream validation error")
		}
	})
}
