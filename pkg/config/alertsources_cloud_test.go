package config

import (
	"strings"
	"testing"
)

func TestValidate_BuiltinAlertSources(t *testing.T) {
	topic := "arn:aws:sns:us-east-1:123456789012:vg-alarms"
	cases := map[string]struct {
		ac   AlertSourcesConfig
		want string
	}{
		"disabled half-written block is fine": {AlertSourcesConfig{CloudWatch: &CloudWatchSourceConfig{}}, ""},
		"cloudwatch ok":                       {AlertSourcesConfig{CloudWatch: &CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{topic}, InsufficientData: "firing"}}, ""},
		"cloudwatch no topics":                {AlertSourcesConfig{CloudWatch: &CloudWatchSourceConfig{Enabled: true}}, "allowed_topic_arns is required"},
		"cloudwatch wildcard":                 {AlertSourcesConfig{CloudWatch: &CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{"arn:aws:sns:*:123456789012:*"}}}, "no wildcards"},
		"cloudwatch not sns":                  {AlertSourcesConfig{CloudWatch: &CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{"vg-alarms"}}}, "not a full SNS topic ARN"},
		"cloudwatch insufficient":             {AlertSourcesConfig{CloudWatch: &CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{topic}, InsufficientData: "warn"}}, "insufficient_data"},
		"cloudwatch empty override path": {AlertSourcesConfig{CloudWatch: &CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{topic},
			SourceOverrides: SourceOverrides{Labels: map[string]string{"host": " "}}}}, "labels has an empty"},
		"gcp static alertname": {AlertSourcesConfig{GCPMonitoring: &GCPMonitoringSourceConfig{Enabled: true,
			SourceOverrides: SourceOverrides{StaticLabels: map[string]string{"alertname": "x"}}}}, "static_labels"},
		"azure ok":             {AlertSourcesConfig{AzureMonitor: &AzureMonitorSourceConfig{Enabled: true}}, ""},
		"pagerduty empty key":  {AlertSourcesConfig{PagerDuty: &PagerDutySourceConfig{Enabled: true, RoutingKeys: []string{""}}}, "routing_keys"},
		"v3 needs secret":      {AlertSourcesConfig{PagerDuty: &PagerDutySourceConfig{WebhooksV3: &PagerDutyV3SourceConfig{Enabled: true}}}, "signing_secrets is required"},
		"v3 ok without events": {AlertSourcesConfig{PagerDuty: &PagerDutySourceConfig{WebhooksV3: &PagerDutyV3SourceConfig{Enabled: true, SigningSecrets: []string{"s"}}}}, ""},
	}
	for name, tc := range cases {
		ac := tc.ac
		err := ac.validate()
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error %v, want it to mention %q", name, err, tc.want)
		}
	}
}

func TestLoad_BuiltinAlertSourcesYAML(t *testing.T) {
	cfg := loadYAML(t, `
loki: {endpoint: http://loki.example.com}
summarizer: {endpoint: http://llm.example.com, model: m}
alert_sources:
  cloudwatch:
    enabled: true
    allowed_topic_arns: [arn:aws:sns:us-east-1:123456789012:vg-alarms]
    dimension_labels: {Hostname: host}
    insufficient_data: resolved
    labels: {team: AlarmDescription}
    static_labels: {cloud: aws}
  gcp_monitoring: {enabled: true}
  azure_monitor:
    enabled: true
    annotations: {metric: data.alertContext.condition.allOf.0.metricName}
  pagerduty:
    enabled: true
    routing_keys: [k1]
    webhooks_v3:
      enabled: true
      signing_secrets: [s1, s2]
      labels: {host: event.data.service.summary}
`)
	ac := cfg.AlertSources
	if ac.CloudWatch == nil || ac.CloudWatch.DimensionLabels["Hostname"] != "host" || ac.CloudWatch.InsufficientData != "resolved" ||
		ac.CloudWatch.Labels["team"] != "AlarmDescription" || ac.CloudWatch.StaticLabels["cloud"] != "aws" {
		t.Errorf("cloudwatch not loaded (inline overrides): %+v", ac.CloudWatch)
	}
	if !ac.GCPMonitoring.Enabled || ac.AzureMonitor.Annotations["metric"] == "" {
		t.Errorf("gcp/azure not loaded: %+v %+v", ac.GCPMonitoring, ac.AzureMonitor)
	}
	if ac.PagerDuty.RoutingKeys[0] != "k1" || len(ac.PagerDuty.WebhooksV3.SigningSecrets) != 2 || ac.PagerDuty.WebhooksV3.Labels["host"] == "" {
		t.Errorf("pagerduty not loaded: %+v %+v", ac.PagerDuty, ac.PagerDuty.WebhooksV3)
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("validate: %v", err)
	}
}
