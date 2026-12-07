package config

import (
	"fmt"
	"strings"
)

// Built-in alert sources for hosted monitoring services. Each one has a
// fixed payload shape, so unlike alert_sources.generic nothing has to be
// mapped for it to work; SourceOverrides only adjusts the result.

// SourceOverrides adjusts what a built-in source produces. Paths use the
// same dot syntax as alert_sources.generic and walk the provider's own
// JSON (for CloudWatch, the alarm message inside the SNS envelope).
// Applied after the built-in mapping: static_labels first, then labels,
// so a mapped path beats both the built-in value and a static label.
// A path that is missing in a given payload leaves the label as it was.
type SourceOverrides struct {
	// Labels maps label name -> path. Mapping host (or namespace and pod)
	// here is how to fix log lookup when the built-in identity is not
	// what your logs are labeled with. alertname may be overridden too.
	Labels map[string]string `yaml:"labels"`
	// Annotations maps annotation name -> path.
	Annotations map[string]string `yaml:"annotations"`
	// StaticLabels are added to every alert from the source.
	StaticLabels map[string]string `yaml:"static_labels"`
}

// CloudWatchSourceConfig enables POST /webhook/cloudwatch: CloudWatch
// alarms delivered by an SNS HTTPS subscription. Every SNS message's
// signature is verified, and only topics listed in AllowedTopicARNs are
// accepted, because a valid signature only proves the message came from
// SNS — anyone can create a topic and subscribe this URL to it.
type CloudWatchSourceConfig struct {
	Enabled bool `yaml:"enabled"`
	// AllowedTopicARNs lists the SNS topics whose messages (including the
	// SubscriptionConfirmation the gateway answers) are accepted. Required.
	AllowedTopicARNs []string `yaml:"allowed_topic_arns"`
	// DimensionLabels maps an alarm dimension name to the label its value
	// is copied into, e.g. {Hostname: host}. Entries here take precedence
	// over the built-in ones; mapping a built-in dimension to "" turns it
	// off. Built-in: InstanceId, DBInstanceIdentifier, DBClusterIdentifier,
	// CacheClusterId, FunctionName, ServiceName, AutoScalingGroupName,
	// ClusterName -> host (first present wins, in that order);
	// Namespace -> namespace, PodName -> pod.
	DimensionLabels map[string]string `yaml:"dimension_labels"`
	// InsufficientData says what an INSUFFICIENT_DATA transition becomes:
	// "ignore" (default: acknowledged, nothing analyzed), "firing", or
	// "resolved".
	InsufficientData string `yaml:"insufficient_data"`
	SourceOverrides  `yaml:",inline"`
}

// GCPMonitoringSourceConfig enables POST /webhook/gcp-monitoring: Google
// Cloud Monitoring's webhook notification channel (schema version 1.2).
type GCPMonitoringSourceConfig struct {
	Enabled         bool `yaml:"enabled"`
	SourceOverrides `yaml:",inline"`
}

// AzureMonitorSourceConfig enables POST /webhook/azure-monitor: Azure
// Monitor action group webhooks with the common alert schema turned on.
type AzureMonitorSourceConfig struct {
	Enabled         bool `yaml:"enabled"`
	SourceOverrides `yaml:",inline"`
}

// PagerDutySourceConfig enables POST /webhook/pagerduty (and the alias
// /webhook/pagerduty/v2/enqueue), which accepts PagerDuty Events API v2
// events, so anything that can send to PagerDuty can send to the gateway.
type PagerDutySourceConfig struct {
	Enabled bool `yaml:"enabled"`
	// RoutingKeys, if set, are the only routing_key values accepted;
	// events with any other key get 403. Empty accepts any routing_key.
	RoutingKeys     []string `yaml:"routing_keys"`
	SourceOverrides `yaml:",inline"`
	// WebhooksV3 enables POST /webhook/pagerduty/v3 for PagerDuty's own
	// outbound webhooks (incident.triggered / incident.resolved).
	WebhooksV3 *PagerDutyV3SourceConfig `yaml:"webhooks_v3"`
}

// PagerDutyV3SourceConfig configures the PagerDuty Webhooks v3 endpoint.
type PagerDutyV3SourceConfig struct {
	Enabled bool `yaml:"enabled"`
	// SigningSecrets are the webhook subscription secrets PagerDuty shows
	// once when the subscription is created. A request passes if its
	// X-PagerDuty-Signature matches any of them (list two while rotating).
	// Required.
	SigningSecrets  []string `yaml:"signing_secrets"`
	SourceOverrides `yaml:",inline"`
}

func (o SourceOverrides) validate(label string) error {
	for name, path := range o.Labels {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(path) == "" {
			return fmt.Errorf("%s.labels has an empty name or path", label)
		}
	}
	for name, path := range o.Annotations {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(path) == "" {
			return fmt.Errorf("%s.annotations has an empty name or path", label)
		}
	}
	for name := range o.StaticLabels {
		if strings.TrimSpace(name) == "" || name == "alertname" {
			return fmt.Errorf("%s.static_labels: empty or alertname key (override alertname under labels)", label)
		}
	}
	return nil
}

// validateBuiltin checks the built-in cloud/SaaS sources. Disabled blocks
// are not checked, so a half-written block can sit in a config turned off.
func (a *AlertSourcesConfig) validateBuiltin() error {
	if c := a.CloudWatch; c != nil && c.Enabled {
		const l = "alert_sources.cloudwatch"
		if len(c.AllowedTopicARNs) == 0 {
			return fmt.Errorf("%s.allowed_topic_arns is required: a valid SNS signature only proves the message came from SNS, not from your topic", l)
		}
		for _, arn := range c.AllowedTopicARNs {
			if !strings.HasPrefix(arn, "arn:aws") || !strings.Contains(arn, ":sns:") || strings.Contains(arn, "*") {
				return fmt.Errorf("%s.allowed_topic_arns: %q is not a full SNS topic ARN (arn:aws:sns:<region>:<account>:<topic>; no wildcards)", l, arn)
			}
		}
		switch c.InsufficientData {
		case "", "ignore", "firing", "resolved":
		default:
			return fmt.Errorf(`%s.insufficient_data %q must be "ignore", "firing" or "resolved"`, l, c.InsufficientData)
		}
		for dim := range c.DimensionLabels {
			if strings.TrimSpace(dim) == "" {
				return fmt.Errorf("%s.dimension_labels has an empty dimension name", l)
			}
		}
		if err := c.SourceOverrides.validate(l); err != nil {
			return err
		}
	}
	if c := a.GCPMonitoring; c != nil && c.Enabled {
		if err := c.SourceOverrides.validate("alert_sources.gcp_monitoring"); err != nil {
			return err
		}
	}
	if c := a.AzureMonitor; c != nil && c.Enabled {
		if err := c.SourceOverrides.validate("alert_sources.azure_monitor"); err != nil {
			return err
		}
	}
	if c := a.PagerDuty; c != nil {
		if c.Enabled {
			for _, k := range c.RoutingKeys {
				if strings.TrimSpace(k) == "" {
					return fmt.Errorf("alert_sources.pagerduty.routing_keys has an empty entry")
				}
			}
			if err := c.SourceOverrides.validate("alert_sources.pagerduty"); err != nil {
				return err
			}
		}
		if v3 := c.WebhooksV3; v3 != nil && v3.Enabled {
			const l = "alert_sources.pagerduty.webhooks_v3"
			if len(v3.SigningSecrets) == 0 {
				return fmt.Errorf("%s.signing_secrets is required: every v3 webhook is signed and the gateway verifies it", l)
			}
			for _, s := range v3.SigningSecrets {
				if strings.TrimSpace(s) == "" {
					return fmt.Errorf("%s.signing_secrets has an empty entry", l)
				}
			}
			if err := v3.SourceOverrides.validate(l); err != nil {
				return err
			}
		}
	}
	return nil
}
