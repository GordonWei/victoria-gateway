package alertsource

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// azureCommonAlert is Azure Monitor's common alert schema, which an action
// group's webhook sends when "Enable the common alert schema" is on.
// Field set from
// https://learn.microsoft.com/en-us/azure/azure-monitor/alerts/alerts-common-schema
// (checked 2026-12-07). alertContext differs per signal type and is not
// interpreted; map anything needed from it with labels/annotations paths.
type azureCommonAlert struct {
	SchemaID string `json:"schemaId"`
	Data     struct {
		Essentials struct {
			AlertID             string   `json:"alertId"`
			AlertRule           string   `json:"alertRule"`
			Severity            string   `json:"severity"`
			SignalType          string   `json:"signalType"`
			MonitorCondition    string   `json:"monitorCondition"`
			MonitoringService   string   `json:"monitoringService"`
			AlertTargetIDs      []string `json:"alertTargetIDs"`
			ConfigurationItems  []string `json:"configurationItems"`
			OriginAlertID       string   `json:"originAlertId"`
			FiredDateTime       string   `json:"firedDateTime"`
			ResolvedDateTime    string   `json:"resolvedDateTime"`
			Description         string   `json:"description"`
			EssentialsVersion   string   `json:"essentialsVersion"`
			AlertContextVersion string   `json:"alertContextVersion"`
		} `json:"essentials"`
	} `json:"data"`
}

const azureCommonSchemaID = "azureMonitorCommonAlertSchema"

// azureSeverity maps Sev0-Sev4 to the words Azure's own documentation
// uses for them.
var azureSeverity = map[string]string{
	"Sev0": "critical",
	"Sev1": "error",
	"Sev2": "warning",
	"Sev3": "informational",
	"Sev4": "verbose",
}

// AzureMonitor handles POST /webhook/azure-monitor.
type AzureMonitor struct {
	Cfg config.AzureMonitorSourceConfig
	Now func() time.Time
}

// Parse converts one common-schema alert. Like Grafana, an alert whose
// target yields no identity is accepted and surfaces as an error entry
// rather than being refused: Azure only records a failed webhook in the
// action group's history, which is not where anyone would see it.
func (z AzureMonitor) Parse(body []byte) (*aiops.WebhookPayload, error) {
	root, err := decodeJSON(body)
	if err != nil {
		return nil, fmt.Errorf("azure-monitor: unmarshal: %w", err)
	}
	var p azureCommonAlert
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("azure-monitor: unmarshal: %w", err)
	}
	if p.SchemaID != azureCommonSchemaID {
		return nil, fmt.Errorf("azure-monitor: schemaId %q is not %q; turn on \"Enable the common alert schema\" for this action group's webhook", p.SchemaID, azureCommonSchemaID)
	}
	e := p.Data.Essentials
	if e.AlertRule == "" {
		return nil, fmt.Errorf("azure-monitor: data.essentials.alertRule is empty")
	}
	var status string
	switch e.MonitorCondition {
	case "Fired":
		status = "firing"
	case "Resolved":
		status = "resolved"
	default:
		return nil, fmt.Errorf("azure-monitor: monitorCondition %q is not Fired or Resolved", e.MonitorCondition)
	}

	labels := map[string]string{"alertname": e.AlertRule}
	if sev, ok := azureSeverity[e.Severity]; ok {
		labels["severity"] = sev
	}
	setIf(labels, "azure_severity", e.Severity)
	setIf(labels, "azure_signal_type", e.SignalType)
	setIf(labels, "azure_monitoring_service", e.MonitoringService)
	var target string
	if len(e.AlertTargetIDs) > 0 {
		target = e.AlertTargetIDs[0]
		setIf(labels, "azure_resource_id", target)
		for k, v := range azureResourceParts(target) {
			setIf(labels, k, v)
		}
	}
	// configurationItems holds the affected resources' names (for a log
	// alert, the computers in the result); the first one is the host. A
	// resource ID's last segment is the fallback.
	host := ""
	if len(e.ConfigurationItems) > 0 {
		host = e.ConfigurationItems[0]
	}
	if host == "" && target != "" {
		host = target[strings.LastIndex(target, "/")+1:]
	}
	setIf(labels, "host", host)

	ann := map[string]string{}
	summary := e.Description
	if summary == "" {
		summary = e.AlertRule
	}
	setIf(ann, "summary", summary)
	setIf(ann, "azure_alert_id", e.AlertID)
	if len(e.AlertTargetIDs) > 1 {
		ann["azure_alert_target_ids"] = strings.Join(e.AlertTargetIDs, ", ")
	}
	applyOverrides(root, z.Cfg.SourceOverrides, labels, ann)

	startsAt := nowFn(z.Now)()
	if t, err := parseLooseTime(e.FiredDateTime); err == nil {
		startsAt = t
	}
	// alertId names one alert instance and is the same in its Fired and
	// Resolved notifications.
	fp := e.AlertID
	if fp == "" {
		fp = e.OriginAlertID
	}
	a := builtAlert(SourceAzureMonitor, status, fp, startsAt, labels, ann, "")
	return payloadOf("azure-monitor/"+e.EssentialsVersion, "", a), nil
}

// azureResourceParts pulls subscription, resource group and resource type
// out of an ARM resource ID
// (/subscriptions/<id>/resourceGroups/<rg>/providers/<ns>/<type>/<name>).
func azureResourceParts(id string) map[string]string {
	out := map[string]string{}
	seg := strings.Split(strings.Trim(id, "/"), "/")
	for i := 0; i+1 < len(seg); i++ {
		switch strings.ToLower(seg[i]) {
		case "subscriptions":
			out["azure_subscription_id"] = seg[i+1]
		case "resourcegroups":
			out["azure_resource_group"] = seg[i+1]
		case "providers":
			if i+2 < len(seg) {
				out["azure_resource_type"] = seg[i+1] + "/" + seg[i+2]
			}
		}
	}
	return out
}
