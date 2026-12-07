package alertsource

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// cloudWatchAlarm is the JSON CloudWatch publishes to SNS when an alarm
// changes state; it arrives as the SNS envelope's Message string. Shape
// from https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/alarm-sns-notification.html
// (checked 2026-12-07). Metric-math alarms carry Trigger.Metrics instead
// of Trigger.Dimensions; composite alarms carry AlarmRule and no Trigger.
type cloudWatchAlarm struct {
	AlarmName        string `json:"AlarmName"`
	AlarmDescription string `json:"AlarmDescription"`
	AWSAccountID     string `json:"AWSAccountId"`
	NewStateValue    string `json:"NewStateValue"`
	NewStateReason   string `json:"NewStateReason"`
	StateChangeTime  string `json:"StateChangeTime"`
	Region           string `json:"Region"` // long name, "US East (N. Virginia)"
	AlarmArn         string `json:"AlarmArn"`
	OldStateValue    string `json:"OldStateValue"`
	AlarmRule        string `json:"AlarmRule"`
	// AlarmTags is only present when the alarm has tag propagation on.
	AlarmTags []struct {
		Key   string `json:"Key"`
		Value string `json:"Value"`
	} `json:"AlarmTags"`
	Trigger *struct {
		MetricName string         `json:"MetricName"`
		Namespace  string         `json:"Namespace"`
		Dimensions []cwDimension  `json:"Dimensions"`
		Metrics    []cwMetricData `json:"Metrics"`
	} `json:"Trigger"`
}

type cwDimension struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type cwMetricData struct {
	MetricStat *struct {
		Metric struct {
			Dimensions []cwDimension `json:"Dimensions"`
		} `json:"Metric"`
	} `json:"MetricStat"`
}

// defaultCloudWatchDimensions is the built-in dimension -> label mapping,
// in precedence order: for each label the first dimension present wins.
// The host candidates go from "names one machine" (an EC2 instance, an
// RDS instance) to "names a group of them" (a service, a cluster), so
// the most specific identity an alarm carries is the one logs are
// searched by. Namespace+PodName is what Container Insights puts on
// EKS pod metrics.
var defaultCloudWatchDimensions = [][2]string{
	{"InstanceId", "host"},
	{"DBInstanceIdentifier", "host"},
	{"DBClusterIdentifier", "host"},
	{"CacheClusterId", "host"},
	{"FunctionName", "host"},
	{"ServiceName", "host"},
	{"AutoScalingGroupName", "host"},
	{"ClusterName", "host"},
	{"Namespace", "namespace"},
	{"PodName", "pod"},
}

// CloudWatch handles POST /webhook/cloudwatch: the SNS envelope, its
// signature, subscription handshakes, and CloudWatch alarm messages.
type CloudWatch struct {
	Cfg      config.CloudWatchSourceConfig
	Verifier *SNSVerifier
	Now      func() time.Time
}

// Parse verifies and converts one SNS delivery. Control messages and
// ignored INSUFFICIENT_DATA transitions return a payload with no alerts.
func (c *CloudWatch) Parse(body []byte) (*aiops.WebhookPayload, error) {
	var m snsMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("cloudwatch: body is not an SNS JSON envelope (is raw message delivery on? it must be off): %w", err)
	}
	switch m.Type {
	case snsTypeNotification, snsTypeSubscribe, snsTypeUnsubscribe:
	default:
		return nil, fmt.Errorf("cloudwatch: SNS message Type %q is not Notification, SubscriptionConfirmation or UnsubscribeConfirmation", m.Type)
	}
	if !c.topicAllowed(m.TopicArn) {
		return nil, forbidden("cloudwatch: SNS topic %q is not in alert_sources.cloudwatch.allowed_topic_arns", m.TopicArn)
	}
	if err := c.Verifier.Verify(m); err != nil {
		return nil, fmt.Errorf("cloudwatch: %w", err)
	}

	switch m.Type {
	case snsTypeSubscribe:
		if err := c.Verifier.confirm(m.SubscribeURL); err != nil {
			return nil, fmt.Errorf("cloudwatch: %w", err)
		}
		log.Printf("webhook/cloudwatch: confirmed SNS subscription to %s", m.TopicArn)
		return emptyPayload("cloudwatch/sns"), nil
	case snsTypeUnsubscribe:
		// Not re-subscribing on our own: an unsubscribe is someone's decision.
		log.Printf("webhook/cloudwatch: SNS reports this endpoint was unsubscribed from %s; alarms from it stop until it is subscribed again", m.TopicArn)
		return emptyPayload("cloudwatch/sns"), nil
	}

	root, err := decodeJSON([]byte(m.Message))
	if err != nil {
		return nil, fmt.Errorf("cloudwatch: SNS Message from %s is not a CloudWatch alarm (not JSON): %w", m.TopicArn, err)
	}
	var alarm cloudWatchAlarm
	if err := json.Unmarshal([]byte(m.Message), &alarm); err != nil || alarm.AlarmName == "" || alarm.NewStateValue == "" {
		return nil, fmt.Errorf("cloudwatch: SNS Message from %s has no AlarmName/NewStateValue; only CloudWatch alarm notifications are supported", m.TopicArn)
	}
	return c.alarm(alarm, root, m)
}

func (c *CloudWatch) topicAllowed(arn string) bool {
	for _, a := range c.Cfg.AllowedTopicARNs {
		if a == arn {
			return true
		}
	}
	return false
}

func (c *CloudWatch) alarm(al cloudWatchAlarm, root any, m snsMessage) (*aiops.WebhookPayload, error) {
	var status string
	switch al.NewStateValue {
	case "ALARM":
		status = "firing"
	case "OK":
		status = "resolved"
	case "INSUFFICIENT_DATA":
		switch c.Cfg.InsufficientData {
		case "firing", "resolved":
			status = c.Cfg.InsufficientData
		default:
			log.Printf("webhook/cloudwatch: alarm %q went to INSUFFICIENT_DATA; ignored (alert_sources.cloudwatch.insufficient_data)", al.AlarmName)
			return emptyPayload("cloudwatch/sns"), nil
		}
	default:
		return nil, fmt.Errorf("cloudwatch: alarm %q NewStateValue %q is not ALARM, OK or INSUFFICIENT_DATA", al.AlarmName, al.NewStateValue)
	}

	region := arnRegion(al.AlarmArn)
	if region == "" {
		region = arnRegion(m.TopicArn)
	}
	labels := map[string]string{"alertname": al.AlarmName}
	setIf(labels, "aws_account_id", al.AWSAccountID)
	setIf(labels, "aws_region", region)
	setIf(labels, "cloudwatch_state", al.NewStateValue)
	dims := map[string]string{}
	if t := al.Trigger; t != nil {
		setIf(labels, "aws_namespace", t.Namespace)
		setIf(labels, "metric_name", t.MetricName)
		for _, d := range t.Dimensions {
			dims[d.Name] = d.Value
		}
		for _, md := range t.Metrics {
			if md.MetricStat == nil {
				continue
			}
			for _, d := range md.MetricStat.Metric.Dimensions {
				if _, seen := dims[d.Name]; !seen {
					dims[d.Name] = d.Value
				}
			}
		}
	}
	// Every dimension is kept as a label under its own name, so routes
	// and maintenance windows can match on it.
	for k, v := range dims {
		if _, taken := labels[k]; !taken && k != "" && v != "" {
			labels[k] = v
		}
	}
	for label, value := range c.dimensionIdentity(dims) {
		labels[label] = value
	}
	// Alarm tags (with tag propagation on) become labels, the way an
	// Alertmanager rule's labels do: a "severity" tag is the severity, a
	// "host" tag beats the host derived from dimensions. Characters
	// outside [A-Za-z0-9_] in a key become '_'
	// (aws:cloudformation:stack-name -> aws_cloudformation_stack_name).
	for _, t := range al.AlarmTags {
		if k := sanitizeLabelName(t.Key); k != "" && k != "alertname" && t.Value != "" {
			labels[k] = t.Value
		}
	}

	ann := map[string]string{}
	summary := al.AlarmDescription
	if summary == "" {
		summary = al.NewStateReason
	}
	setIf(ann, "summary", summary)
	setIf(ann, "description", al.NewStateReason)
	setIf(ann, "cloudwatch_alarm_arn", al.AlarmArn)
	setIf(ann, "cloudwatch_alarm_rule", al.AlarmRule)
	setIf(ann, "sns_message_id", m.MessageID)
	applyOverrides(root, c.Cfg.SourceOverrides, labels, ann)

	startsAt := nowFn(c.Now)()
	if t, err := parseLooseTime(al.StateChangeTime); err == nil {
		startsAt = t
	} else if t, err := parseLooseTime(m.Timestamp); err == nil {
		startsAt = t
	}

	// The alarm ARN names one alarm in one account and region; ALARM and
	// the following OK share it, so OK clears the dedup entry ALARM made.
	fp := al.AlarmArn
	if fp == "" {
		fp = al.AWSAccountID + ":" + region + ":" + al.AlarmName
	}
	a := builtAlert(SourceCloudWatch, status, fp, startsAt, labels, ann, cloudWatchConsoleURL(region, al.AlarmName))
	return payloadOf("cloudwatch/sns", m.TopicArn, a), nil
}

// dimensionIdentity applies the operator's dimension_labels, then the
// built-in ones, giving each label the first dimension present.
func (c *CloudWatch) dimensionIdentity(dims map[string]string) map[string]string {
	var order [][2]string
	opNames := make([]string, 0, len(c.Cfg.DimensionLabels))
	for d := range c.Cfg.DimensionLabels {
		opNames = append(opNames, d)
	}
	sort.Strings(opNames)
	for _, d := range opNames {
		if l := c.Cfg.DimensionLabels[d]; l != "" {
			order = append(order, [2]string{d, l})
		}
	}
	for _, p := range defaultCloudWatchDimensions {
		if _, overridden := c.Cfg.DimensionLabels[p[0]]; !overridden {
			order = append(order, p)
		}
	}
	out := map[string]string{}
	for _, p := range order {
		if v := dims[p[0]]; v != "" {
			if _, set := out[p[1]]; !set {
				out[p[1]] = v
			}
		}
	}
	return out
}

func sanitizeLabelName(k string) string {
	b := []byte(k)
	for i, c := range b {
		if !(c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			b[i] = '_'
		}
	}
	return string(b)
}

// arnRegion returns the region field of an ARN (arn:partition:service:region:...).
func arnRegion(arn string) string {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 || parts[0] != "arn" {
		return ""
	}
	return parts[3]
}

func cloudWatchConsoleURL(region, alarm string) string {
	if region == "" || alarm == "" {
		return ""
	}
	return fmt.Sprintf("https://%s.console.aws.amazon.com/cloudwatch/home?region=%s#alarmsV2:alarm/%s", region, region, url.PathEscape(alarm))
}
