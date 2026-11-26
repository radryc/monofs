package logengine

import (
	"encoding/base64"
	"testing"
)

func TestParseSearchIndexConfig(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	cfg, err := ParseSearchIndexConfig("off", "", "", 3)
	if err != nil || cfg != nil {
		t.Fatalf("off config = %+v, %v", cfg, err)
	}
	cfg, err = ParseSearchIndexConfig("sse", key, "acme", 3)
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil || cfg.Tenant != "acme" || cfg.NgramSize != 3 || cfg.Keys == nil {
		t.Fatalf("sse config = %+v", cfg)
	}
	if _, err := ParseSearchIndexConfig("sse", "", "", 3); err == nil {
		t.Fatal("expected missing key error")
	}
	if _, err := ParseSearchIndexConfig("sse", "not-base64", "", 3); err == nil {
		t.Fatal("expected invalid key error")
	}
	if _, err := ParseSearchIndexConfig("unknown", key, "", 3); err == nil {
		t.Fatal("expected unknown mode error")
	}
	if _, err := ParseSearchIndexConfig("sse", key, "", 1); err == nil {
		t.Fatal("expected invalid ngram size error")
	}
}
