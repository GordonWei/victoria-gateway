package config

import "testing"

func TestValidate_CloudOnly(t *testing.T) {
	legacy := func() *Config {
		return &Config{
			Loki:  LokiConfig{Endpoint: "http://loki:3100"},
			Cloud: &CloudConfig{Provider: "bedrock", Region: "us-east-1", Model: "m"},
		}
	}
	if err := legacy().Validate(); err != nil {
		t.Fatalf("cloud-only with cloud = %v, want nil", err)
	}
	if !legacy().CloudOnly() || validConfig().CloudOnly() {
		t.Error("CloudOnly() should be true only without summarizer.endpoint")
	}

	// No summarizer and no cloud: still refused.
	c := legacy()
	c.Cloud = nil
	wantErrContaining(t, c.Validate(), "summarizer.endpoint is not set")

	// api_key alone (it can come from an env var) is fine.
	c = legacy()
	c.Summarizer.APIKey = "from-env"
	if err := c.Validate(); err != nil {
		t.Errorf("cloud-only with only summarizer.api_key = %v, want nil", err)
	}

	// Any other summarizer setting without an endpoint is refused.
	for name, mut := range map[string]func(*LLMConfig){
		"model":     func(s *LLMConfig) { s.Model = "m" },
		"timeout":   func(s *LLMConfig) { s.TimeoutSec = 30 },
		"fallbacks": func(s *LLMConfig) { s.Fallbacks = []LLMConfig{{Endpoint: "http://b", Model: "b"}} },
		"probe":     func(s *LLMConfig) { s.ProbeTimeoutSec = intp(3) },
		"breaker":   func(s *LLMConfig) { s.BreakerFailures = intp(3) },
		"cooldown":  func(s *LLMConfig) { s.BreakerCooldownSec = intp(30) },
	} {
		c := legacy()
		mut(&c.Summarizer)
		if err := c.Validate(); err == nil {
			t.Errorf("%s set without summarizer.endpoint: Validate() = nil, want an error", name)
		} else {
			wantErrContaining(t, err, "other summarizer settings are")
		}
	}

	// Hybrid: every route needs an escalation target.
	h := validHybridConfig()
	h.Summarizer = LLMConfig{}
	if err := h.Validate(); err != nil {
		t.Fatalf("cloud-only hybrid with targets on every route = %v, want nil", err)
	}
	h.HybridRoutes[1].Escalation = nil
	delete(h.EscalationTargets, "default")
	wantErrContaining(t, h.Validate(), "route(s) default have no escalation target")
}
