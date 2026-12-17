package config

import (
	"os"
	"path/filepath"
	"testing"
)

func a2aBase() *Config {
	c := validConfig()
	c.Summarizer.Endpoint = "http://local-llm"
	c.A2A = &A2AConfig{Enabled: true, BearerToken: testToken32, AuditStdout: true}
	return c
}

func TestA2A_DefaultsAreClosed(t *testing.T) {
	c := validConfig()
	if c.A2AEnabled() {
		t.Fatal("A2AEnabled with no a2a block")
	}
	c.A2A = &A2AConfig{}
	if err := c.Validate(); err != nil {
		t.Fatalf("disabled a2a block: %v", err)
	}
	a := &A2AConfig{}
	if a.AllowEscalation || a.IncludeLogExcerpt || len(a.AllowedNamespaces)+len(a.AllowedHosts) != 0 {
		t.Fatal("a zero A2AConfig is not closed")
	}
	if a.EffectiveListenAddr() != ":8096" || a.EffectiveMaxExcerptRunes() != 2000 || a.EffectiveMaxLookbackMinutes() != 60 || a.EffectiveDefaultLookbackMinutes() != 15 || !a.ModelExtractionEnabled() {
		t.Fatal("defaults")
	}
	if a.EffectivePublicURL() != "http://localhost:8096" {
		t.Fatalf("public url default %q", a.EffectivePublicURL())
	}
	a.MaxLookbackMinutes = 5
	if a.EffectiveDefaultLookbackMinutes() != 5 {
		t.Fatal("default lookback not capped by max")
	}
}

func TestA2A_Validate(t *testing.T) {
	if err := a2aBase().Validate(); err != nil {
		t.Fatalf("minimal a2a: %v", err)
	}
	c := a2aBase()
	c.A2A.AuditStdout = false
	wantErrContaining(t, c.Validate(), "no audit sink")
	c.RAG = &RAGConfig{Enabled: true, PostgresDSN: "postgres://u@db/x", EmbeddingEndpoint: "http://emb", EmbeddingModel: "m"}
	if err := c.Validate(); err != nil {
		t.Fatalf("rag audit as the sink: %v", err)
	}

	c = a2aBase()
	c.Summarizer = LLMConfig{}
	c.Cloud = &CloudConfig{Provider: "openai-compatible", Endpoint: "http://x", Model: "m"}
	wantErrContaining(t, c.Validate(), "summarizer.endpoint is empty")

	for _, tc := range []struct {
		mut  func(*A2AConfig)
		want string
	}{
		{func(a *A2AConfig) { a.BearerToken = "" }, "never runs unauthenticated"},
		{func(a *A2AConfig) { a.BearerToken = "short" }, "at least 32"},
		{func(a *A2AConfig) { a.PublicURL = "ftp://x" }, "public_url"},
		{func(a *A2AConfig) { a.ListenAddr = ":8090" }, "same address as listen_addr"},
		{func(a *A2AConfig) { a.Callers = []A2ACaller{{Name: "x y", BearerToken: testToken32 + "1"}} }, "name"},
		{func(a *A2AConfig) { a.Callers = []A2ACaller{{Name: "x", BearerToken: testToken32}} }, "same bearer token"},
		{func(a *A2AConfig) {
			a.Callers = []A2ACaller{{Name: "x", BearerToken: testToken32 + "1", Skills: []string{"rm_rf"}}}
		}, "unknown skill"},
		{func(a *A2AConfig) { a.Callers = []A2ACaller{{Name: "default", BearerToken: testToken32 + "1"}} }, "used twice"},
		{func(a *A2AConfig) { a.IdentityHeader = &A2AIdentityHeader{Name: "X-User"} }, "trusted_callers"},
		{func(a *A2AConfig) {
			a.IdentityHeader = &A2AIdentityHeader{Name: "X-User", TrustedCallers: []string{"nobody"}}
		}, "no caller named"},
		{func(a *A2AConfig) {
			a.IdentityHeader = &A2AIdentityHeader{Name: "Authorization", TrustedCallers: []string{"default"}}
		}, "cannot be Authorization"},
		{func(a *A2AConfig) { a.AllowedNamespaces = []string{"a b"} }, "allowed_namespaces"},
		{func(a *A2AConfig) { a.AllowedHosts = []string{"a/b"} }, "allowed_hosts"},
		{func(a *A2AConfig) { a.MaxLookbackMinutes = 5000 }, "max_lookback_minutes"},
		{func(a *A2AConfig) { a.MaxExcerptRunes = 5000 }, "max_excerpt_runes"},
		{func(a *A2AConfig) { a.MaxConcurrent = 100 }, "max_concurrent"},
		{func(a *A2AConfig) { a.MaxTasks = -1 }, "max_tasks"},
		{func(a *A2AConfig) { a.TaskTimeoutSec = 10000 }, "task_timeout_sec"},
		{func(a *A2AConfig) { a.AllowEscalation = true }, "no escalation target"},
	} {
		c := a2aBase()
		tc.mut(c.A2A)
		wantErrContaining(t, c.Validate(), tc.want)
	}
}

func TestA2A_CallersAndEnv(t *testing.T) {
	t.Setenv("VG_TEST_CALLER_TOKEN", testToken32+"zz")
	c := a2aBase()
	c.A2A.Callers = []A2ACaller{{Name: "gw", BearerTokenEnv: "VG_TEST_CALLER_TOKEN", Skills: []string{A2ASkillTriageAlert}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	cs := c.A2A.ResolvedCallers()
	if len(cs) != 2 || cs[0].Name != "default" || len(cs[0].Skills) != 2 || cs[1].Token != testToken32+"zz" || len(cs[1].Skills) != 1 {
		t.Fatalf("resolved callers = %+v", cs)
	}
	c.A2A.Callers[0].BearerToken = "x"
	wantErrContaining(t, c.Validate(), "both bearer_token and bearer_token_env")
}

func TestA2A_EnvTokenAndSourceID(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(p, []byte("loki:\n  endpoint: http://loki\nsummarizer:\n  endpoint: http://llm\na2a:\n  enabled: true\n  audit_stdout: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VICTORIA_GATEWAY_A2A_BEARER_TOKEN", testToken32)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.A2A.BearerToken != testToken32 {
		t.Fatal("env token not applied")
	}
	found := false
	for _, id := range c.AlertSourceIDs() {
		if id == SourceA2A {
			found = true
		}
	}
	if !found {
		t.Fatal("a2a not a known alert source when enabled")
	}
}
