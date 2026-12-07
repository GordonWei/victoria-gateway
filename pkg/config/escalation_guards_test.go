package config

import (
	"reflect"
	"strings"
	"testing"
)

// guardConfig is a hybrid config with two targets, Grafana and one
// generic source enabled, and RAG on — everything the two escalation
// guards can refer to.
func guardConfig() *Config {
	return &Config{
		Loki:       LokiConfig{Endpoint: "http://loki:3100"},
		Summarizer: LLMConfig{Endpoint: "http://llm:1234", Model: "m"},
		LogSources: map[string]*LogSourceConfig{"onprem": {Type: "loki"}},
		EscalationTargets: map[string]*CloudConfig{
			"cheap":  {Provider: "anthropic", Model: "m"},
			"costly": {Provider: "anthropic", Model: "m"},
		},
		HybridRoutes: []HybridRouteConfig{
			{Default: true, LogSource: "onprem", Escalation: EscalationList{"costly", "cheap"}},
		},
		AlertSources: &AlertSourcesConfig{
			Grafana: &GrafanaSourceConfig{Enabled: true},
			Generic: []GenericSourceConfig{{Name: "zabbix", Fields: GenericSourceField{AlertName: "a"}}},
		},
		RAG: &RAGConfig{Enabled: true, PostgresDSN: "postgres://example.com/db", EmbeddingEndpoint: "http://emb", EmbeddingModel: "e"},
	}
}

func TestAlertSourceIDs(t *testing.T) {
	if got := validConfig().AlertSourceIDs(); !reflect.DeepEqual(got, []string{"alertmanager"}) {
		t.Errorf("no alert_sources: %v, want just alertmanager", got)
	}
	want := []string{"alertmanager", "generic:zabbix", "grafana"}
	if got := guardConfig().AlertSourceIDs(); !reflect.DeepEqual(got, want) {
		t.Errorf("AlertSourceIDs = %v, want %v", got, want)
	}
}

func TestValidate_AllowedSources(t *testing.T) {
	cases := map[string]struct {
		sources []string
		want    string
	}{
		"unset":                {nil, ""},
		"alertmanager only":    {[]string{"alertmanager"}, ""},
		"all three":            {[]string{"alertmanager", "grafana", "generic:zabbix"}, ""},
		"empty list":           {[]string{}, "escalation_targets.costly.allowed_sources is set but empty"},
		"duplicate":            {[]string{"grafana", "grafana"}, `escalation_targets.costly.allowed_sources lists "grafana" more than once`},
		"unknown":              {[]string{"cloudwatch"}, `escalation_targets.costly.allowed_sources: unknown alert source "cloudwatch" (this config receives alerts from "alertmanager", "generic:zabbix", "grafana")`},
		"undefined generic":    {[]string{"generic:nagios"}, `escalation_targets.costly.allowed_sources: "generic:nagios" is not defined — there is no alert_sources.generic entry named "nagios"`},
		"path form of generic": {[]string{"generic/zabbix"}, `generic sources are written "generic:zabbix"`},
		"case matters":         {[]string{"Alertmanager"}, `unknown alert source "Alertmanager"`},
	}
	for name, c := range cases {
		cfg := guardConfig()
		cfg.EscalationTargets["costly"].AllowedSources = c.sources
		err := cfg.Validate()
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", name, err, c.want)
		}
	}
}

func TestValidate_AllowedSources_GrafanaNotEnabled(t *testing.T) {
	cfg := guardConfig()
	cfg.AlertSources.Grafana = nil
	cfg.EscalationTargets["cheap"].AllowedSources = []string{"grafana"}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), `escalation_targets.cheap.allowed_sources: "grafana" is not enabled — set alert_sources.grafana.enabled: true`) {
		t.Errorf("err = %v", err)
	}
}

func TestValidate_AllowedSources_LegacyBlocks(t *testing.T) {
	cfg := validConfig()
	cfg.Cloud = &CloudConfig{Provider: "anthropic", Model: "m", AllowedSources: []string{"alertmanager"}}
	cfg.CloudFallbacks = []*CloudConfig{{Provider: "anthropic", Model: "m", AllowedSources: []string{"grafana"}}}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), `cloud_fallbacks[0].allowed_sources: "grafana" is not enabled`) {
		t.Errorf("err = %v, want the cloud_fallbacks[0] label", err)
	}
	cfg.CloudFallbacks[0].AllowedSources = []string{"alertmanager"}
	if err := cfg.Validate(); err != nil {
		t.Errorf("valid legacy allowed_sources: %v", err)
	}
	cfg.Cloud.AllowedSources = []string{"nope"}
	if err := cfg.Validate(); err == nil || !strings.HasPrefix(err.Error(), "cloud.allowed_sources: unknown alert source") {
		t.Errorf("err = %v, want it to name cloud.allowed_sources", err)
	}
}

func TestValidate_SkipIfRecentlyConfirmed(t *testing.T) {
	cases := map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"off (nil)": {func(c *Config) { c.Escalation.SkipIfRecentlyConfirmed = nil }, ""},
		"off (0)":   {func(c *Config) { c.Escalation.SkipIfRecentlyConfirmed.WithinHours = 0 }, ""},
		"on":        {func(*Config) {}, ""},
		"negative":  {func(c *Config) { c.Escalation.SkipIfRecentlyConfirmed.WithinHours = -1 }, "within_hours must be >= 0"},
		"bypass while off": {func(c *Config) {
			c.Escalation.SkipIfRecentlyConfirmed.WithinHours = 0
			c.Escalation.SkipIfRecentlyConfirmed.Bypass = []map[string]string{{"severity": "critical"}}
		}, "bypass is set but within_hours is 0"},
		"rag off":    {func(c *Config) { c.RAG = nil }, "escalation.skip_if_recently_confirmed is set but rag.enabled is not"},
		"rag false":  {func(c *Config) { c.RAG.Enabled = false }, "rag.enabled is not"},
		"cloud-only": {func(c *Config) { c.Summarizer = LLMConfig{} }, "no summarizer is configured (cloud-only)"},
		"empty bypass": {func(c *Config) {
			c.Escalation.SkipIfRecentlyConfirmed.Bypass = []map[string]string{{}}
		}, "bypass[0] is empty"},
		"bad bypass glob": {func(c *Config) {
			c.Escalation.SkipIfRecentlyConfirmed.Bypass = []map[string]string{{"severity": "crit[ical"}}
		}, "escalation.skip_if_recently_confirmed.bypass[0]: matcher \"severity\""},
		"good bypass": {func(c *Config) {
			c.Escalation.SkipIfRecentlyConfirmed.Bypass = []map[string]string{{"severity": "critical"}, {"team": "pay*"}}
		}, ""},
	}
	for name, c := range cases {
		cfg := guardConfig()
		cfg.Escalation.SkipIfRecentlyConfirmed = &SkipIfRecentlyConfirmedConfig{WithinHours: 6}
		c.mutate(cfg)
		err := cfg.Validate()
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", name, err, c.want)
		}
	}
}

func TestValidate_SkipIfRecentlyConfirmed_NoCloud(t *testing.T) {
	cfg := validConfig()
	cfg.RAG = &RAGConfig{Enabled: true, PostgresDSN: "postgres://example.com/db", EmbeddingEndpoint: "http://emb", EmbeddingModel: "e"}
	cfg.Escalation.SkipIfRecentlyConfirmed = &SkipIfRecentlyConfirmedConfig{WithinHours: 2}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "cloud is not configured") {
		t.Errorf("err = %v, want the no-cloud error", err)
	}
}

func TestLoad_EscalationGuardsYAML(t *testing.T) {
	cfg := loadYAML(t, `
summarizer: {endpoint: "http://llm", model: m}
loki: {endpoint: "http://loki"}
cloud:
  provider: anthropic
  model: m
  allowed_sources: [alertmanager, "generic:zabbix"]
escalation:
  skip_if_recently_confirmed:
    within_hours: 6
    bypass:
      - {severity: critical}
`)
	if got := cfg.Cloud.AllowedSources; !reflect.DeepEqual(got, []string{"alertmanager", "generic:zabbix"}) {
		t.Errorf("allowed_sources = %v", got)
	}
	s := cfg.Escalation.SkipIfRecentlyConfirmed
	if s == nil || s.WithinHours != 6 || len(s.Bypass) != 1 || s.Bypass[0]["severity"] != "critical" {
		t.Errorf("skip_if_recently_confirmed = %+v", s)
	}
	if s.Window().Hours() != 6 {
		t.Errorf("Window = %v", s.Window())
	}

	empty := loadYAML(t, `
summarizer: {endpoint: "http://llm", model: m}
loki: {endpoint: "http://loki"}
cloud: {provider: anthropic, model: m, allowed_sources: []}
`)
	if empty.Cloud.AllowedSources == nil {
		t.Fatal("allowed_sources: [] parsed as nil; Validate could not tell it from unset")
	}
	if err := empty.Validate(); err == nil || !strings.Contains(err.Error(), "cloud.allowed_sources is set but empty") {
		t.Errorf("err = %v", err)
	}
}

func TestSkipIfRecentlyConfirmed_WindowNilSafe(t *testing.T) {
	var s *SkipIfRecentlyConfirmedConfig
	if s.Window() != 0 {
		t.Error("nil Window should be 0")
	}
}

func TestAlertSourceIDs_Builtin(t *testing.T) {
	c := guardConfig()
	c.AlertSources.CloudWatch = &CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{"arn:aws:sns:us-east-1:123456789012:t"}}
	c.AlertSources.GCPMonitoring = &GCPMonitoringSourceConfig{Enabled: true}
	c.AlertSources.AzureMonitor = &AzureMonitorSourceConfig{Enabled: false}
	c.AlertSources.PagerDuty = &PagerDutySourceConfig{WebhooksV3: &PagerDutyV3SourceConfig{Enabled: true, SigningSecrets: []string{"s"}}}
	want := []string{"alertmanager", "cloudwatch", "gcp-monitoring", "generic:zabbix", "grafana", "pagerduty-v3"}
	if got := c.AlertSourceIDs(); !reflect.DeepEqual(got, want) {
		t.Errorf("AlertSourceIDs = %v, want %v", got, want)
	}
	c.EscalationTargets["costly"].AllowedSources = []string{"cloudwatch", "pagerduty-v3"}
	if err := c.Validate(); err != nil {
		t.Errorf("enabled built-in sources should be accepted: %v", err)
	}
	c.EscalationTargets["costly"].AllowedSources = []string{"azure-monitor"}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "azure-monitor") {
		t.Errorf("a disabled source should be refused, got %v", err)
	}
}
