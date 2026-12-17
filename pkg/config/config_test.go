package config

import (
	"os"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func validConfig() *Config {
	return &Config{
		Loki:       LokiConfig{Endpoint: "http://loki:3100"},
		Summarizer: LLMConfig{Endpoint: "http://llm:1234", Model: "m"},
	}
}

func TestValidate_MinimalValid(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil for a minimal valid config", err)
	}
}

func TestValidate_MissingLokiEndpoint(t *testing.T) {
	c := validConfig()
	c.Loki.Endpoint = ""
	if err := c.Validate(); err == nil {
		t.Error("expected an error when loki.endpoint is empty")
	}
}

func TestValidate_LogSourceNil_LokiEndpointStillRequired(t *testing.T) {
	c := validConfig()
	c.Loki.Endpoint = ""
	c.LogSource = nil
	if err := c.Validate(); err == nil {
		t.Error("expected an error when log_source is nil (defaults to loki) and loki.endpoint is empty")
	}
}

func TestValidate_LogSourceExplicitLoki_LokiEndpointRequired(t *testing.T) {
	c := validConfig()
	c.Loki.Endpoint = ""
	c.LogSource = &LogSourceConfig{Type: "loki"}
	if err := c.Validate(); err == nil {
		t.Error("expected an error when log_source.type is explicitly \"loki\" and loki.endpoint is empty")
	}
}

func TestValidate_LogSourceCloudWatch_LokiEndpointNotRequired(t *testing.T) {
	c := validConfig()
	c.Loki.Endpoint = "" // cloudwatch doesn't need it
	c.LogSource = &LogSourceConfig{
		Type: "cloudwatch",
		CloudWatch: &CloudWatchConfig{
			Region:        "us-east-1",
			LogGroupNames: []string{"/aws/lambda/my-fn"},
		},
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil when cloudwatch is fully configured", err)
	}
}

func TestValidate_LogSourceCloudWatch_MissingFields(t *testing.T) {
	c := validConfig()
	c.LogSource = &LogSourceConfig{Type: "cloudwatch"} // no CloudWatch block at all
	if err := c.Validate(); err == nil {
		t.Error("expected an error when log_source.type is cloudwatch but log_source.cloudwatch is missing")
	}

	c.LogSource.CloudWatch = &CloudWatchConfig{Region: "us-east-1"} // no log group names
	if err := c.Validate(); err == nil {
		t.Error("expected an error when cloudwatch.log_group_names is empty")
	}
}

func TestValidate_LogSourceGCPLogging_LokiEndpointNotRequired(t *testing.T) {
	c := validConfig()
	c.Loki.Endpoint = ""
	c.LogSource = &LogSourceConfig{
		Type:       "gcp_logging",
		GCPLogging: &GCPLoggingConfig{ProjectID: "my-project"},
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil when gcp_logging is fully configured", err)
	}
}

func TestValidate_LogSourceGCPLogging_MissingProjectID(t *testing.T) {
	c := validConfig()
	c.LogSource = &LogSourceConfig{Type: "gcp_logging", GCPLogging: &GCPLoggingConfig{}}
	if err := c.Validate(); err == nil {
		t.Error("expected an error when gcp_logging.project_id is empty")
	}
}

func TestValidate_LogSourceUnknownType(t *testing.T) {
	c := validConfig()
	c.LogSource = &LogSourceConfig{Type: "splunk"}
	if err := c.Validate(); err == nil {
		t.Error("expected an error for an unrecognized log_source.type")
	}
}

func TestValidate_MissingSummarizerEndpoint(t *testing.T) {
	c := validConfig()
	c.Summarizer.Endpoint = ""
	if err := c.Validate(); err == nil {
		t.Error("expected an error when summarizer.endpoint is empty")
	}
}

func TestValidate_AlwaysCloudWithoutCloud(t *testing.T) {
	c := validConfig()
	c.Escalation.AlwaysCloud = []string{"SomeAlert"}
	if err := c.Validate(); err == nil {
		t.Error("expected an error when escalation.always_cloud is set but cloud is nil")
	}
}

func TestValidate_AlwaysCloudWithCloud_OK(t *testing.T) {
	c := validConfig()
	c.Escalation.AlwaysCloud = []string{"SomeAlert"}
	c.Cloud = &CloudConfig{APIKey: "k"}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil when cloud is configured", err)
	}
}

func TestValidate_NegativeMaxPerHour(t *testing.T) {
	c := validConfig()
	c.Escalation.MaxPerHour = -1
	if err := c.Validate(); err == nil {
		t.Error("expected an error when escalation.max_per_hour is negative")
	}
}

func TestValidate_WebhookAuthEmptyUsername(t *testing.T) {
	c := validConfig()
	c.WebhookAuth = &WebhookAuthConfig{Username: "", Password: "secret"}
	if err := c.Validate(); err == nil {
		t.Error("expected an error when webhook_auth.username is empty")
	}
}

func TestValidate_WebhookAuthEmptyPassword(t *testing.T) {
	c := validConfig()
	c.WebhookAuth = &WebhookAuthConfig{Username: "user", Password: ""}
	if err := c.Validate(); err == nil {
		t.Error("expected an error when webhook_auth.password is empty")
	}
}

func TestValidate_WebhookAuthBothSet_OK(t *testing.T) {
	c := validConfig()
	c.WebhookAuth = &WebhookAuthConfig{Username: "user", Password: "secret"}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil when both webhook_auth fields are set", err)
	}
}

func TestValidate_RAGEnabledMissingFields(t *testing.T) {
	c := validConfig()
	c.RAG = &RAGConfig{Enabled: true}
	if err := c.Validate(); err == nil {
		t.Error("expected an error when rag.enabled is true but postgres_dsn/embedding_endpoint/embedding_model are missing")
	}
}

func TestValidate_RAGEnabledComplete_OK(t *testing.T) {
	c := validConfig()
	c.RAG = &RAGConfig{
		Enabled:           true,
		PostgresDSN:       "postgres://u:p@h/db",
		EmbeddingEndpoint: "http://llm:1234",
		EmbeddingModel:    "bge-m3",
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil for a fully-configured rag block", err)
	}
}

func TestValidate_RAGDisabled_FieldsNotRequired(t *testing.T) {
	c := validConfig()
	c.RAG = &RAGConfig{Enabled: false}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil when rag.enabled is false (fields shouldn't be required)", err)
	}
}

// --- notifications block validation ---

func validNotifications() *NotificationsConfig {
	return &NotificationsConfig{
		Channels: []NotifyChannelConfig{
			{Name: "ops", Type: "telegram", BotToken: "t", ChatID: 1},
			{Name: "itsm", Type: "webhook", URL: "http://itsm/api"},
		},
		Routes: []NotifyRouteConfig{
			{Matchers: map[string]string{"severity": "critical"}, Channels: []string{"ops", "itsm"}},
			{Default: true, Channels: []string{"ops"}},
		},
	}
}

func TestValidate_Notifications_OK(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil", err)
	}
}

func TestValidate_Notifications_NoRoutes(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Routes = nil
	if err := c.Validate(); err == nil {
		t.Error("expected error when notifications has channels but no routes")
	}
}

func TestValidate_Notifications_DuplicateChannelName(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Channels = append(c.Notifications.Channels, NotifyChannelConfig{Name: "ops", Type: "webhook", URL: "http://x"})
	if err := c.Validate(); err == nil {
		t.Error("expected error for duplicate channel name")
	}
}

func TestValidate_Notifications_TelegramMissingToken(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Channels[0].BotToken = ""
	if err := c.Validate(); err == nil {
		t.Error("expected error for telegram channel without bot_token")
	}
}

func TestValidate_Notifications_WebhookMissingURL(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Channels[1].URL = ""
	if err := c.Validate(); err == nil {
		t.Error("expected error for webhook channel without url")
	}
}

func TestValidate_Notifications_UnknownChannelType(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Channels[0].Type = "slack"
	if err := c.Validate(); err == nil {
		t.Error("expected error for unknown channel type")
	}
}

func TestValidate_Notifications_RouteUndefinedChannel(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Routes[0].Channels = []string{"nope"}
	if err := c.Validate(); err == nil {
		t.Error("expected error for route referencing undefined channel")
	}
}

func TestValidate_Notifications_NonDefaultRouteNeedsMatchers(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Routes[0].Matchers = nil
	if err := c.Validate(); err == nil {
		t.Error("expected error for non-default route without matchers")
	}
}

func TestValidate_Notifications_RouteAfterDefaultUnreachable(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Routes = []NotifyRouteConfig{
		{Default: true, Channels: []string{"ops"}},
		{Matchers: map[string]string{"severity": "critical"}, Channels: []string{"ops"}},
	}
	if err := c.Validate(); err == nil {
		t.Error("expected error for a route after the default route")
	}
}

func TestValidate_Notifications_DefaultWithMatchers(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Routes[1].Matchers = map[string]string{"x": "y"}
	if err := c.Validate(); err == nil {
		t.Error("expected error for a default route that also has matchers")
	}
}

// --- rag similarity threshold / shutdown grace ---

func TestValidate_RAGSimilarityThresholdOutOfRange(t *testing.T) {
	c := validConfig()
	c.RAG = &RAGConfig{Enabled: true, PostgresDSN: "d", EmbeddingEndpoint: "e", EmbeddingModel: "m", SimilarityThreshold: 1.5}
	if err := c.Validate(); err == nil {
		t.Error("expected error for similarity_threshold > 1")
	}
}

func TestValidate_AuditLogWithoutRAGEnabled(t *testing.T) {
	c := validConfig()
	c.RAG = &RAGConfig{Enabled: false, AuditLog: boolPtr(true)}
	if err := c.Validate(); err == nil {
		t.Error("expected error for audit_log: true without rag.enabled: true")
	}
}

func TestValidate_AuditLogWithRAGEnabled_OK(t *testing.T) {
	c := validConfig()
	c.RAG = &RAGConfig{Enabled: true, PostgresDSN: "d", EmbeddingEndpoint: "e", EmbeddingModel: "m", AuditLog: boolPtr(true)}
	if err := c.Validate(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func boolPtr(b bool) *bool { return &b }

func TestAuditEnabled_Defaults(t *testing.T) {
	var nilCfg *RAGConfig
	cases := []struct {
		name string
		cfg  *RAGConfig
		want bool
	}{
		{"nil RAG config", nilCfg, false},
		{"RAG disabled", &RAGConfig{Enabled: false}, false},
		{"RAG enabled, audit_log unset -> on by default", &RAGConfig{Enabled: true}, true},
		{"RAG enabled, audit_log true", &RAGConfig{Enabled: true, AuditLog: boolPtr(true)}, true},
		{"RAG enabled, audit_log false -> opt out", &RAGConfig{Enabled: true, AuditLog: boolPtr(false)}, false},
	}
	for _, tc := range cases {
		if got := tc.cfg.AuditEnabled(); got != tc.want {
			t.Errorf("%s: AuditEnabled() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestValidate_AuditLogFalseWithoutRAGEnabled_OK(t *testing.T) {
	c := validConfig()
	c.RAG = &RAGConfig{Enabled: false, AuditLog: boolPtr(false)}
	if err := c.Validate(); err != nil {
		t.Errorf("explicit audit_log: false without RAG should be fine: %v", err)
	}
}

func TestLoad_AuditLogYAML(t *testing.T) {
	var r RAGConfig
	if err := yaml.Unmarshal([]byte("enabled: true\n"), &r); err != nil || r.AuditLog != nil {
		t.Fatalf("unset audit_log should stay nil, got %v (err %v)", r.AuditLog, err)
	}
	if err := yaml.Unmarshal([]byte("enabled: true\naudit_log: false\n"), &r); err != nil || r.AuditLog == nil || *r.AuditLog {
		t.Fatalf("audit_log: false should parse to a false pointer, got %v (err %v)", r.AuditLog, err)
	}
}

func TestValidate_NegativeShutdownGrace(t *testing.T) {
	c := validConfig()
	c.ShutdownGraceSec = -1
	if err := c.Validate(); err == nil {
		t.Error("expected error for negative shutdown_grace_sec")
	}
}

func TestValidate_WebhookOutbox(t *testing.T) {
	rag := func() *RAGConfig {
		return &RAGConfig{Enabled: true, PostgresDSN: "postgres://u:p@h/db", EmbeddingEndpoint: "http://llm:1234", EmbeddingModel: "bge-m3"}
	}
	c := validConfig()
	c.WebhookOutbox, c.RAG = true, rag()
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "webhook_async") {
		t.Errorf("outbox without async: err = %v, want one naming webhook_async", err)
	}
	c = validConfig()
	c.WebhookOutbox, c.WebhookAsync = true, true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "rag.enabled") {
		t.Errorf("outbox without rag: err = %v, want one naming rag.enabled", err)
	}
	c.RAG = rag()
	if err := c.Validate(); err != nil {
		t.Errorf("outbox with async and rag: err = %v, want nil", err)
	}
}

// --- summarizer timeout_sec ---

func TestValidate_NegativeSummarizerTimeout(t *testing.T) {
	c := validConfig()
	c.Summarizer.TimeoutSec = -1
	if err := c.Validate(); err == nil {
		t.Error("expected error for negative summarizer.timeout_sec")
	}
}

func TestValidate_SummarizerTimeout_ZeroAndPositiveOK(t *testing.T) {
	c := validConfig()
	c.Summarizer.TimeoutSec = 0
	if err := c.Validate(); err != nil {
		t.Errorf("timeout_sec 0 should be valid (client default), got %v", err)
	}
	c.Summarizer.TimeoutSec = 180
	if err := c.Validate(); err != nil {
		t.Errorf("timeout_sec 180 should be valid, got %v", err)
	}
}

func TestValidate_JudgeNil_NoError(t *testing.T) {
	c := validConfig()
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil when judge is not configured", err)
	}
}

func TestValidate_JudgeThresholdOutOfRange(t *testing.T) {
	for _, threshold := range []float64{-0.1, 1.1} {
		c := validConfig()
		c.Judge = &JudgeConfig{APIKey: "k", EscalateThreshold: threshold}
		if err := c.Validate(); err == nil {
			t.Errorf("expected an error for judge.escalate_threshold = %v", threshold)
		}
	}
}

func TestValidate_JudgeThresholdInRange(t *testing.T) {
	for _, threshold := range []float64{0, 0.5, 0.70, 1.0} {
		c := validConfig()
		c.Judge = &JudgeConfig{APIKey: "k", EscalateThreshold: threshold}
		if err := c.Validate(); err != nil {
			t.Errorf("judge.escalate_threshold = %v should be valid, got %v", threshold, err)
		}
	}
}

func TestLoad_ParsesJudgeConfig(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.yaml"
	yaml := "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\njudge:\n  api_key: \"sk-test\"\n  escalate_threshold: 0.8\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Judge == nil || cfg.Judge.APIKey != "sk-test" || cfg.Judge.EscalateThreshold != 0.8 {
		t.Errorf("Judge = %+v, want APIKey=sk-test EscalateThreshold=0.8", cfg.Judge)
	}
}

func TestLoad_ParsesSummarizerTimeoutSec(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.yaml"
	yaml := "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\n  timeout_sec: 180\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Summarizer.TimeoutSec != 180 {
		t.Errorf("timeout_sec = %d, want 180", cfg.Summarizer.TimeoutSec)
	}
}

// --- env var overrides ---

func writeTempConfig(t *testing.T, yamlBody string) string {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/config.yaml"
	if err := os.WriteFile(path, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

func TestLoad_EnvOverride_SummarizerAPIKey(t *testing.T) {
	path := writeTempConfig(t, "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\n  api_key: \"from-yaml\"\n")
	t.Setenv("VICTORIA_GATEWAY_SUMMARIZER_API_KEY", "from-env")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Summarizer.APIKey != "from-env" {
		t.Errorf("Summarizer.APIKey = %q, want the env override to win", cfg.Summarizer.APIKey)
	}
}

func TestLoad_EnvOverride_UnsetVarLeavesYAMLValue(t *testing.T) {
	path := writeTempConfig(t, "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\n  api_key: \"from-yaml\"\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Summarizer.APIKey != "from-yaml" {
		t.Errorf("Summarizer.APIKey = %q, want the yaml value untouched when the env var isn't set", cfg.Summarizer.APIKey)
	}
}

func TestLoad_EnvOverride_JudgeAPIKey_OnlyAppliesIfBlockExists(t *testing.T) {
	path := writeTempConfig(t, "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\n")
	t.Setenv("VICTORIA_GATEWAY_JUDGE_API_KEY", "should-be-ignored")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Judge != nil {
		t.Errorf("Judge = %+v, want nil — the env var must not auto-create a judge: block that config.yaml never had", cfg.Judge)
	}
}

func TestLoad_EnvOverride_JudgeAPIKey_OverridesWhenBlockExists(t *testing.T) {
	path := writeTempConfig(t, "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\njudge:\n  api_key: \"from-yaml\"\n")
	t.Setenv("VICTORIA_GATEWAY_JUDGE_API_KEY", "from-env")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Judge.APIKey != "from-env" {
		t.Errorf("Judge.APIKey = %q, want from-env", cfg.Judge.APIKey)
	}
}

func TestLoad_EnvOverride_RAGPostgresDSNAndGiteaToken(t *testing.T) {
	path := writeTempConfig(t, "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\nrag:\n  enabled: true\n  postgres_dsn: \"from-yaml-dsn\"\n  embedding_endpoint: \"http://e\"\n  embedding_model: \"m\"\n  gitea:\n    endpoint: \"https://gitea.example\"\n    token: \"from-yaml-token\"\n    owner: \"o\"\n    repo: \"r\"\n")
	t.Setenv("VICTORIA_GATEWAY_RAG_POSTGRES_DSN", "from-env-dsn")
	t.Setenv("VICTORIA_GATEWAY_GITEA_TOKEN", "from-env-token")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RAG.PostgresDSN != "from-env-dsn" {
		t.Errorf("RAG.PostgresDSN = %q, want from-env-dsn", cfg.RAG.PostgresDSN)
	}
	if cfg.RAG.Gitea.Token != "from-env-token" {
		t.Errorf("RAG.Gitea.Token = %q, want from-env-token", cfg.RAG.Gitea.Token)
	}
}

func TestValidate_Notifications_WebhookBodyTemplate(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Channels[1].BodyTemplate = `{"text": {{json .Text}}}`
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil for a template using the json func", err)
	}

	// slack and truncate must be known to the validation stub too, or a
	// template the notifier accepts would be refused at startup.
	c.Notifications.Channels[1].BodyTemplate = `{"text": {{json (truncate 20000 (slack .Text))}}}`
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil for a template using slack and truncate", err)
	}

	c.Notifications.Channels[1].BodyTemplate = `{"text": {{json .Text}`
	wantErrContaining(t, c.Validate(), "body_template does not parse")

	c.Notifications.Channels[1].BodyTemplate = `{"text": {{nosuchfunc .Text}}}`
	wantErrContaining(t, c.Validate(), "body_template does not parse")
}

func TestValidate_Notifications_TelegramRejectsBodyTemplate(t *testing.T) {
	c := validConfig()
	c.Notifications = validNotifications()
	c.Notifications.Channels[0].BodyTemplate = `{}`
	wantErrContaining(t, c.Validate(), "body_template only applies to type webhook")
}

func TestLoad_MetricsOptionsAndEnvOverride(t *testing.T) {
	path := writeTempConfig(t, "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\nmetrics_listen_addr: \":9091\"\nmetrics_auth:\n  username: \"prom\"\n  password: \"from-yaml\"\n")
	t.Setenv("VICTORIA_GATEWAY_METRICS_AUTH_PASSWORD", "from-env")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MetricsListenAddr != ":9091" || cfg.MetricsAuth == nil || cfg.MetricsAuth.Username != "prom" || cfg.MetricsAuth.Password != "from-env" {
		t.Errorf("metrics options = %q %+v", cfg.MetricsListenAddr, cfg.MetricsAuth)
	}
}

func TestCompareOffsetDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"": 0, "1w": 7 * 24 * time.Hour, "1d12h": 36 * time.Hour, "90m": 90 * time.Minute, " 24h ": 24 * time.Hour,
	} {
		got, err := (&PrometheusSourceConfig{CompareOffset: in}).CompareOffsetDuration()
		if err != nil || got != want {
			t.Errorf("%q → %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"1", "w", "-1w", "1.5d", "1y", "0w", "1 w"} {
		if _, err := (&PrometheusSourceConfig{CompareOffset: bad}).CompareOffsetDuration(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	c := validConfig()
	c.MetricsSource = &MetricsSourceConfig{Prometheus: &PrometheusSourceConfig{Endpoint: "http://p:9090", CompareOffset: "a week"}}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "compare_offset") {
		t.Errorf("Validate err = %v, want compare_offset", err)
	}
}

func TestValidate_NewLogSources(t *testing.T) {
	es := func(e ElasticsearchConfig) *LogSourceConfig {
		return &LogSourceConfig{Type: "elasticsearch", Elasticsearch: &e}
	}
	cases := []struct {
		name string
		ls   *LogSourceConfig
		want string // "" = valid
	}{
		{"docker, empty block", &LogSourceConfig{Type: "docker"}, ""},
		{"docker, tcp proxy", &LogSourceConfig{Type: "docker", Docker: &DockerLogsConfig{Endpoint: "tcp://socket-proxy:2375", Host: "box"}}, ""},
		{"docker, https with TLS", &LogSourceConfig{Type: "docker", Docker: &DockerLogsConfig{Endpoint: "https://h:2376", CAFile: "ca", CertFile: "c", KeyFile: "k"}}, ""},
		{"docker, bad scheme", &LogSourceConfig{Type: "docker", Docker: &DockerLogsConfig{Endpoint: "/var/run/docker.sock"}}, "docker.endpoint"},
		{"docker, TLS on tcp", &LogSourceConfig{Type: "docker", Docker: &DockerLogsConfig{Endpoint: "tcp://h:2375", CAFile: "ca"}}, "https://"},
		{"docker, cert without key", &LogSourceConfig{Type: "docker", Docker: &DockerLogsConfig{Endpoint: "https://h:2376", CertFile: "c"}}, "go together"},
		{"docker, negative", &LogSourceConfig{Type: "docker", Docker: &DockerLogsConfig{MaxContainers: -1}}, "negative"},
		{"es, basic", es(ElasticsearchConfig{Endpoint: "https://es:9200", Index: "logs-*", Username: "vg", Password: "p"}), ""},
		{"es, api key", es(ElasticsearchConfig{Endpoint: "http://es:9200", Index: "logs-*", APIKey: "k"}), ""},
		{"es, no index", es(ElasticsearchConfig{Endpoint: "http://es:9200"}), "endpoint/index"},
		{"es, no block", &LogSourceConfig{Type: "elasticsearch"}, "endpoint/index"},
		{"es, bad url", es(ElasticsearchConfig{Endpoint: "es:9200", Index: "a"}), "http(s)://"},
		{"es, both auths", es(ElasticsearchConfig{Endpoint: "http://es:9200", Index: "a", Username: "u", APIKey: "k"}), "not both"},
		{"es, password alone", es(ElasticsearchConfig{Endpoint: "http://es:9200", Index: "a", Password: "p"}), "username"},
		{"none", &LogSourceConfig{Type: "none"}, ""},
		{"typo", &LogSourceConfig{Type: "elastic"}, `"docker", "elasticsearch" or "none"`},
	}
	for _, tc := range cases {
		c := validConfig()
		c.Loki.Endpoint = "" // none of these need Loki
		c.LogSource = tc.ls
		err := c.Validate()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: Validate() = %v, want nil", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: Validate() = %v, want an error mentioning %q", tc.name, err, tc.want)
		}
	}
}

func TestLoad_EnvOverride_ElasticsearchSecrets(t *testing.T) {
	path := writeTempConfig(t, `summarizer:
  endpoint: "http://llm:1234"
  model: "m"
log_source:
  type: elasticsearch
  elasticsearch:
    endpoint: "http://es:9200"
    index: "logs-*"
    username: "vg"
log_sources:
  site-b:
    type: elasticsearch
    elasticsearch:
      endpoint: "http://es-b:9200"
      index: "logs-*"
`)
	t.Setenv("VICTORIA_GATEWAY_ELASTICSEARCH_PASSWORD", "legacy-pw")
	t.Setenv("VICTORIA_GATEWAY_LOG_SOURCE_SITE_B_API_KEY", "b-key")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.LogSource.Elasticsearch.Password != "legacy-pw" {
		t.Errorf("legacy password = %q", cfg.LogSource.Elasticsearch.Password)
	}
	if cfg.LogSources["site-b"].Elasticsearch.APIKey != "b-key" {
		t.Errorf("log_sources.site-b api_key = %q", cfg.LogSources["site-b"].Elasticsearch.APIKey)
	}
}

func TestJudgeEnabled(t *testing.T) {
	var nilJ *JudgeConfig
	cases := []struct {
		j    *JudgeConfig
		want bool
	}{
		{nilJ, false},
		{&JudgeConfig{}, false},
		{&JudgeConfig{APIKey: "k"}, true},
		{&JudgeConfig{Endpoint: "http://h:8092/v1/systemone"}, true},
	}
	for _, c := range cases {
		if got := c.j.Enabled(); got != c.want {
			t.Errorf("Enabled(%+v) = %v, want %v", c.j, got, c.want)
		}
	}
}

func TestValidate_JudgeEndpoint(t *testing.T) {
	for ep, ok := range map[string]bool{
		"http://judge.example:8092/v1/systemone": true,
		"https://api.typesafe.ai/v1/systemone":   true,
		"judge.example:8092":                     false,
		"ftp://h/x":                              false,
	} {
		c := validConfig()
		c.Judge = &JudgeConfig{Endpoint: ep}
		err := c.Validate()
		if ok && err != nil {
			t.Errorf("endpoint %q should be valid, got %v", ep, err)
		}
		if !ok && err == nil {
			t.Errorf("endpoint %q should be rejected", ep)
		}
	}
}

func TestLoad_ParsesJudgeEndpointModel(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.yaml"
	yaml := "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\njudge:\n  endpoint: \"http://judge.example:8092/v1/systemone\"\n  model: \"nemotron-3.5-decision\"\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Judge.Enabled() || cfg.Judge.Endpoint != "http://judge.example:8092/v1/systemone" || cfg.Judge.Model != "nemotron-3.5-decision" || cfg.Judge.APIKey != "" {
		t.Errorf("Judge = %+v", cfg.Judge)
	}
}

func TestValidate_JudgeTimeoutNegative(t *testing.T) {
	c := validConfig()
	c.Judge = &JudgeConfig{Endpoint: "http://h:8092/v1/systemone", TimeoutSec: -1}
	if err := c.Validate(); err == nil {
		t.Error("expected an error for negative judge.timeout_sec")
	}
}

func TestJudgeAlwaysEscalate(t *testing.T) {
	base := "loki:\n  endpoint: \"http://loki:3100\"\nsummarizer:\n  endpoint: \"http://llm:1234\"\n  model: \"m\"\njudge:\n  endpoint: \"http://judge.example:8092/v1/systemone\"\n"
	tests := []struct {
		name  string
		extra string
		want  []string
	}{
		{"key absent -> default list", "", []string{"SSLCertExpiringSoon"}},
		{"explicit empty list -> off", "  always_escalate_alerts: []\n", []string{}},
		{"explicit list replaces default", "  always_escalate_alerts: [\"NodeDown\", \"BackupFailed\"]\n", []string{"NodeDown", "BackupFailed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(writeTempConfig(t, base+tt.extra))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			got := cfg.Judge.AlwaysEscalate()
			if len(got) != len(tt.want) {
				t.Fatalf("AlwaysEscalate() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("AlwaysEscalate() = %v, want %v", got, tt.want)
				}
			}
		})
	}
	var nilJudge *JudgeConfig
	if nilJudge.AlwaysEscalate() != nil {
		t.Error("nil JudgeConfig must give no always-escalate list")
	}
}
