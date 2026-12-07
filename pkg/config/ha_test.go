package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestValidate_HA(t *testing.T) {
	rag := func() *RAGConfig {
		return &RAGConfig{Enabled: true, PostgresDSN: "postgres://u:p@h/db", EmbeddingEndpoint: "http://llm:1234", EmbeddingModel: "bge-m3"}
	}
	c := validConfig()
	if c.HAEnabled() {
		t.Fatal("HA on by default")
	}
	c.HA = &HAConfig{Enabled: true}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "rag.enabled") {
		t.Errorf("ha without rag: err = %v, want one naming rag.enabled", err)
	}
	c.RAG = rag()
	if err := c.Validate(); err != nil {
		t.Errorf("ha with rag: %v", err)
	}
	if c.HA.EffectiveLeaseSec() != DefaultHALeaseSec || c.HA.EffectiveRefreshSec() != DefaultHARefreshSec {
		t.Errorf("defaults = %d/%d", c.HA.EffectiveLeaseSec(), c.HA.EffectiveRefreshSec())
	}
	for _, bad := range []HAConfig{{Enabled: true, LeaseSec: 1}, {Enabled: true, LeaseSec: 301}, {Enabled: true, RefreshSec: -1}} {
		c.HA = &bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "ha.") {
			t.Errorf("%+v: err = %v", bad, err)
		}
	}
	// A disabled block with good values is fine without RAG.
	c = validConfig()
	c.HA = &HAConfig{Enabled: false, LeaseSec: 30}
	if err := c.Validate(); err != nil {
		t.Errorf("disabled ha block: %v", err)
	}
}

func TestHAConfig_YAML(t *testing.T) {
	var c Config
	if err := yaml.Unmarshal([]byte("ha:\n  enabled: true\n  lease_sec: 20\n  refresh_sec: 2\n"), &c); err != nil {
		t.Fatal(err)
	}
	if !c.HAEnabled() || c.HA.EffectiveLeaseSec() != 20 || c.HA.EffectiveRefreshSec() != 2 {
		t.Fatalf("parsed %+v", c.HA)
	}
}
