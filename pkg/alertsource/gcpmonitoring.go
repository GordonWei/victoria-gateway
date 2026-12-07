package alertsource

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// gcpIncident is the body a Cloud Monitoring webhook notification channel
// POSTs, schema version 1.2. Field set from
// https://cloud.google.com/monitoring/support/notification-options#webhooks
// (the "Webhook schema" / sample payload; checked 2026-12-07).
type gcpIncident struct {
	Version  string `json:"version"`
	Incident struct {
		IncidentID          string      `json:"incident_id"`
		ScopingProjectID    string      `json:"scoping_project_id"`
		URL                 string      `json:"url"`
		StartedAt           json.Number `json:"started_at"`
		EndedAt             json.Number `json:"ended_at"`
		State               string      `json:"state"`
		Summary             string      `json:"summary"`
		ObservedValue       string      `json:"observed_value"`
		ThresholdValue      string      `json:"threshold_value"`
		ResourceDisplayName string      `json:"resource_display_name"`
		ResourceName        string      `json:"resource_name"`
		Resource            struct {
			Type   string            `json:"type"`
			Labels map[string]string `json:"labels"`
		} `json:"resource"`
		Metric struct {
			Type        string `json:"type"`
			DisplayName string `json:"displayName"`
		} `json:"metric"`
		Metadata struct {
			SystemLabels map[string]string `json:"system_labels"`
			UserLabels   map[string]string `json:"user_labels"`
		} `json:"metadata"`
		PolicyName       string            `json:"policy_name"`
		PolicyUserLabels map[string]string `json:"policy_user_labels"`
		ConditionName    string            `json:"condition_name"`
		Severity         string            `json:"severity"`
		Documentation    struct {
			Content string `json:"content"`
		} `json:"documentation"`
	} `json:"incident"`
}

// GCPMonitoring handles POST /webhook/gcp-monitoring.
type GCPMonitoring struct {
	Cfg config.GCPMonitoringSourceConfig
	Now func() time.Time
}

// Parse converts one incident notification. An incident whose resource
// yields no host or Kubernetes identity is still accepted: it reaches the
// notification channels as an error entry, the way an Alertmanager alert
// without a host label does, instead of disappearing into Cloud
// Monitoring's delivery-failure log where nobody looks.
func (g GCPMonitoring) Parse(body []byte) (*aiops.WebhookPayload, error) {
	root, err := decodeJSON(body)
	if err != nil {
		return nil, fmt.Errorf("gcp-monitoring: unmarshal: %w", err)
	}
	var p gcpIncident
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("gcp-monitoring: unmarshal: %w", err)
	}
	in := p.Incident
	name := in.PolicyName
	if name == "" {
		name = in.ConditionName
	}
	if name == "" {
		return nil, fmt.Errorf("gcp-monitoring: incident has no policy_name or condition_name (is this a Cloud Monitoring webhook body?)")
	}
	var status string
	switch in.State {
	case "open":
		status = "firing"
	case "closed":
		status = "resolved"
	default:
		return nil, fmt.Errorf("gcp-monitoring: incident.state %q is not open or closed", in.State)
	}

	labels := map[string]string{}
	// Policy user labels first, so they can never replace what follows.
	for k, v := range in.PolicyUserLabels {
		setIf(labels, k, v)
	}
	for k, v := range in.Resource.Labels {
		setIf(labels, k, v)
	}
	labels["alertname"] = name
	setIf(labels, "gcp_project", in.ScopingProjectID)
	setIf(labels, "resource_type", in.Resource.Type)
	setIf(labels, "metric_type", in.Metric.Type)
	if sev := strings.ToLower(in.Severity); sev != "" && sev != "no severity" {
		labels["severity"] = sev
	}
	for k, v := range gcpIdentity(in.Resource.Type, in.Resource.Labels, in.Metadata.SystemLabels, in.ResourceDisplayName) {
		labels[k] = v
	}

	ann := map[string]string{}
	setIf(ann, "summary", in.Summary)
	setIf(ann, "description", in.Documentation.Content)
	setIf(ann, "gcp_incident_url", in.URL)
	setIf(ann, "observed_value", in.ObservedValue)
	setIf(ann, "threshold_value", in.ThresholdValue)
	applyOverrides(root, g.Cfg.SourceOverrides, labels, ann)

	startsAt := nowFn(g.Now)()
	if n, err := strconv.ParseInt(in.StartedAt.String(), 10, 64); err == nil && n > 0 {
		startsAt = time.Unix(n, 0)
	}
	// incident_id is shared by an incident's open and closed notices and
	// its repeat notifications.
	a := builtAlert(SourceGCPMonitoring, status, in.IncidentID, startsAt, labels, ann, in.URL)
	return payloadOf("gcp-monitoring/"+p.Version, in.ScopingProjectID, a), nil
}

// gcpIdentity derives host or namespace/pod from a monitored resource.
// Resource types and label names are from
// https://cloud.google.com/monitoring/api/resources.
func gcpIdentity(rtype string, rl, system map[string]string, displayName string) map[string]string {
	out := map[string]string{}
	switch rtype {
	case "k8s_container", "k8s_pod":
		setIf(out, "namespace", rl["namespace_name"])
		setIf(out, "pod", rl["pod_name"])
		setIf(out, "container", rl["container_name"])
		setIf(out, "cluster", rl["cluster_name"])
		return out
	case "k8s_node":
		setIf(out, "host", rl["node_name"])
		setIf(out, "cluster", rl["cluster_name"])
		return out
	case "gce_instance":
		// The instance name is what a VM's hostname and its log lines
		// carry; the numeric instance_id is only a fallback.
		for _, v := range []string{system["name"], displayName, rl["instance_id"]} {
			if v != "" {
				out["host"] = v
				return out
			}
		}
		return out
	case "cloudsql_database":
		setIf(out, "host", rl["database_id"])
		return out
	case "cloud_run_revision":
		setIf(out, "host", rl["service_name"])
		return out
	case "uptime_url":
		setIf(out, "host", rl["host"])
		return out
	}
	for _, k := range []string{"host", "instance_id", "node_name"} {
		if v := rl[k]; v != "" {
			out["host"] = v
			return out
		}
	}
	return out
}
