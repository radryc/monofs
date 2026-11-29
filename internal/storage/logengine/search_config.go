package logengine

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/radryc/sse"
)

// ParseSearchIndexConfig turns CLI/environment values into a search index
// config. mode is "off" or "sse"; the key is base64-encoded 32 bytes.
func ParseSearchIndexConfig(mode, keyText, tenant string, ngramSize int) (*SearchIndexConfig, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "off", "false", "disabled":
		return nil, nil
	case "sse", "on", "true", "enabled":
	default:
		return nil, fmt.Errorf("unsupported telemetry search %q (want off or sse)", mode)
	}
	if ngramSize < 0 || ngramSize == 1 || ngramSize > 16 {
		return nil, fmt.Errorf("telemetry search ngram size must be 0 or 2..16, got %d", ngramSize)
	}
	keyText = strings.TrimSpace(keyText)
	if keyText == "" {
		return nil, fmt.Errorf("telemetry search key is required when telemetry search is enabled")
	}
	material, err := base64.StdEncoding.DecodeString(keyText)
	if err != nil {
		material, err = base64.RawStdEncoding.DecodeString(keyText)
	}
	if err != nil {
		return nil, fmt.Errorf("telemetry search key must be base64: %w", err)
	}
	if len(material) != 32 {
		return nil, fmt.Errorf("telemetry search key must be 32 bytes, got %d", len(material))
	}
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		tenant = "default"
	}
	provider, err := sse.NewStaticKeyProvider(tenant, material)
	if err != nil {
		return nil, err
	}
	return &SearchIndexConfig{
		Keys:      provider,
		Tenant:    tenant,
		NgramSize: ngramSize,
	}, nil
}
