package alertsource

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/config"
)

func mutateJSON(t *testing.T, raw []byte, mutate func(map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	mutate(m)
	b, _ := json.Marshal(m)
	return b
}

func obj(m map[string]any, path ...string) map[string]any {
	for _, p := range path {
		m = m[p].(map[string]any)
	}
	return m
}

var fixedNow = func() time.Time { return time.Date(2026, 12, 7, 3, 30, 0, 0, time.UTC) }

// gcp_monitoring_official.json is the version 1.2 example packet from
// https://cloud.google.com/monitoring/support/notification-options#webhooks
// (copied as-is on 2026-12-07; the page now lives under docs.cloud.google.com).
func TestGCPMonitoring_OfficialExample(t *testing.T) {
	p, err := GCPMonitoring{}.Parse(readFixture(t, "gcp_monitoring_official.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	if a.Status != "resolved" || a.Labels["alertname"] != "Monitor-Project-Cluster" {
		t.Errorf("closed incident should resolve: %+v", a)
	}
	// gce_instance: the VM name (resource_display_name here) beats the numeric id.
	if a.Labels["host"] != "gke-cluster-1-default-pool-e2df4cbd-dgp3" || a.Labels["instance_id"] != "11223344" || a.Labels["zone"] != "us-central1-c" {
		t.Errorf("identity/resource labels: %v", a.Labels)
	}
	if a.Fingerprint != "gcp-monitoring:0.opqiw61fsv7p" || a.StartsAt != "2020-01-01T01:01:01Z" {
		t.Errorf("fingerprint/startsAt: %s %s", a.Fingerprint, a.StartsAt)
	}
	if _, has := a.Labels["severity"]; has {
		t.Errorf(`"no severity" should not become a label: %v`, a.Labels)
	}
	if a.Labels["user-label-1"] != "important label" || a.Labels["gcp_project"] != "internal-project" || a.Labels["metric_type"] != "compute.googleapis.com/instance/cpu/utilization" {
		t.Errorf("labels: %v", a.Labels)
	}
	if !strings.HasPrefix(a.Annotations["summary"], "CPU utilization for internal-project") || a.Annotations["threshold_value"] != "0.9" || !strings.HasPrefix(a.GeneratorURL, "https://console.cloud.google.com/monitoring/") {
		t.Errorf("annotations/url: %v %s", a.Annotations, a.GeneratorURL)
	}
	if p.Version != "gcp-monitoring/1.2" {
		t.Errorf("version = %q", p.Version)
	}
}

func TestGCPMonitoring_OpenK8sAndOverrides(t *testing.T) {
	body := mutateJSON(t, readFixture(t, "gcp_monitoring_official.json"), func(m map[string]any) {
		in := obj(m, "incident")
		in["state"] = "open"
		in["severity"] = "Critical"
		in["resource"] = map[string]any{"type": "k8s_container", "labels": map[string]any{
			"project_id": "internal-project", "location": "us-central1", "cluster_name": "prod",
			"namespace_name": "shop", "pod_name": "cart-7d9f", "container_name": "app"}}
	})
	p, err := GCPMonitoring{}.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	if a.Status != "firing" || a.Labels["severity"] != "critical" {
		t.Errorf("status/severity: %+v", a)
	}
	if d, _, ok := a.AffectedIdentity(); !ok || d != "shop/cart-7d9f" {
		t.Errorf("k8s identity = %q %v (labels %v)", d, ok, a.Labels)
	}

	ov := GCPMonitoring{Cfg: config.GCPMonitoringSourceConfig{SourceOverrides: config.SourceOverrides{
		Labels: map[string]string{"host": "incident.metric.labels.instance_name", "namespace": "incident.nope"},
	}}}
	p, err = ov.Parse(readFixture(t, "gcp_monitoring_official.json"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Alerts[0].Labels["host"] != "the name of the VM instance" {
		t.Errorf("labels override: %v", p.Alerts[0].Labels)
	}
	if _, set := p.Alerts[0].Labels["namespace"]; set {
		t.Errorf("a path missing from the payload must leave the label unset")
	}
}

func TestGCPMonitoring_NoIdentityAcceptedAndRejects(t *testing.T) {
	body := mutateJSON(t, readFixture(t, "gcp_monitoring_official.json"), func(m map[string]any) {
		in := obj(m, "incident")
		in["resource"] = map[string]any{"type": "global", "labels": map[string]any{"project_id": "internal-project"}}
	})
	p, err := GCPMonitoring{}.Parse(body)
	if err != nil {
		t.Fatalf("no identity should still be accepted: %v", err)
	}
	if _, _, ok := p.Alerts[0].AffectedIdentity(); ok {
		t.Errorf("global resource should have no identity: %v", p.Alerts[0].Labels)
	}
	for name, b := range map[string][]byte{
		"bad json":  []byte("{"),
		"bad state": mutateJSON(t, readFixture(t, "gcp_monitoring_official.json"), func(m map[string]any) { obj(m, "incident")["state"] = "acked" }),
		"no policy": mutateJSON(t, readFixture(t, "gcp_monitoring_official.json"), func(m map[string]any) {
			delete(obj(m, "incident"), "policy_name")
			delete(obj(m, "incident"), "condition_name")
		}),
	} {
		if _, err := (GCPMonitoring{}).Parse(b); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// azure_common_official.json is the sample alert payload from
// https://learn.microsoft.com/en-us/azure/azure-monitor/alerts/alerts-common-schema
// (copied as-is on 2026-12-07, "<subscription ID>" placeholders included).
func TestAzureMonitor_OfficialExample(t *testing.T) {
	p, err := AzureMonitor{}.Parse(readFixture(t, "azure_common_official.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	if a.Status != "resolved" || a.Labels["alertname"] != "WCUS-R2-Gen2" || a.Labels["severity"] != "informational" || a.Labels["azure_severity"] != "Sev3" {
		t.Errorf("status/labels: %+v", a)
	}
	if a.Labels["host"] != "wcus-r2-gen2" || a.Labels["azure_resource_group"] != "pipelinealertrg" || a.Labels["azure_resource_type"] != "microsoft.compute/virtualmachines" {
		t.Errorf("resource labels: %v", a.Labels)
	}
	if a.Fingerprint != "azure-monitor:/subscriptions/<subscription ID>/providers/Microsoft.AlertsManagement/alerts/aaaa0a0a-bb1b-cc2c-dd3d-eeeeee4e4e4e" {
		t.Errorf("fingerprint = %q", a.Fingerprint)
	}
	if a.StartsAt != "2019-03-22T13:58:24Z" || a.Annotations["summary"] != "WCUS-R2-Gen2" {
		t.Errorf("startsAt/summary: %s %v", a.StartsAt, a.Annotations)
	}
}

func TestAzureMonitor_FiredFallbacksOverridesRejects(t *testing.T) {
	fired := mutateJSON(t, readFixture(t, "azure_common_official.json"), func(m map[string]any) {
		e := obj(m, "data", "essentials")
		e["monitorCondition"] = "Fired"
		e["severity"] = "Sev0"
		e["configurationItems"] = []any{}
	})
	p, err := AzureMonitor{}.Parse(fired)
	if err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	if a.Status != "firing" || a.Labels["severity"] != "critical" || a.Labels["host"] != "wcus-r2-gen2" {
		t.Errorf("fired / resource-id fallback: %+v", a)
	}
	// Same alertId as the Resolved notice, so Resolved clears it.
	if a.Fingerprint != "azure-monitor:/subscriptions/<subscription ID>/providers/Microsoft.AlertsManagement/alerts/aaaa0a0a-bb1b-cc2c-dd3d-eeeeee4e4e4e" {
		t.Errorf("fingerprint = %q", a.Fingerprint)
	}

	ov := AzureMonitor{Cfg: config.AzureMonitorSourceConfig{SourceOverrides: config.SourceOverrides{
		Labels:      map[string]string{"metric": "data.alertContext.condition.allOf.0.metricName", "alertname": "data.customProperties.Key1"},
		Annotations: map[string]string{"metric_value": "data.alertContext.condition.allOf.0.metricValue"},
	}}}
	p, err = ov.Parse(fired)
	if err != nil {
		t.Fatal(err)
	}
	if a := p.Alerts[0]; a.Labels["metric"] != "Percentage CPU" || a.Labels["alertname"] != "Value1" || a.Annotations["metric_value"] != "7.727" {
		t.Errorf("overrides: %v %v", a.Labels, a.Annotations)
	}

	noTarget := mutateJSON(t, fired, func(m map[string]any) {
		e := obj(m, "data", "essentials")
		e["alertTargetIDs"] = []any{}
	})
	p, err = AzureMonitor{}.Parse(noTarget)
	if err != nil {
		t.Fatalf("no target should be accepted: %v", err)
	}
	if _, _, ok := p.Alerts[0].AffectedIdentity(); ok {
		t.Errorf("no targets, no identity: %v", p.Alerts[0].Labels)
	}

	for name, b := range map[string][]byte{
		"old schema": []byte(`{"schemaId":"AzureMonitorMetricAlert","data":{"status":"Activated"}}`),
		"condition":  mutateJSON(t, fired, func(m map[string]any) { obj(m, "data", "essentials")["monitorCondition"] = "Acknowledged" }),
		"no rule":    mutateJSON(t, fired, func(m map[string]any) { obj(m, "data", "essentials")["alertRule"] = "" }),
	} {
		if _, err := (AzureMonitor{}).Parse(b); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// pagerduty_events_v2.json is the trigger example from
// https://developer.pagerduty.com/docs/send-alert-event (now
// docs.pagerduty.com/developer/send-alert-event; checked 2026-12-07),
// with the link/image URLs replaced by example.com ones.
func TestPagerDuty_OfficialTrigger(t *testing.T) {
	p, err := PagerDuty{}.Parse(readFixture(t, "pagerduty_events_v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	want := map[string]string{
		"alertname": "DISK at 99% on machine prod-datapipe03.example.com", "host": "prod-datapipe03.example.com",
		"severity": "critical", "component": "mysql", "group": "prod-datapipe", "class": "disk",
	}
	for k, v := range want {
		if a.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, a.Labels[k], v)
		}
	}
	if a.Status != "firing" || a.Fingerprint != "pagerduty:srv01/mysql" || a.StartsAt != "2015-07-17T08:42:58Z" {
		t.Errorf("status/fp/startsAt: %+v", a)
	}
	if !strings.Contains(a.Annotations["custom_details"], `"free space":"1%"`) && !strings.Contains(a.Annotations["custom_details"], `"free space": "1%"`) {
		t.Errorf("custom_details: %v", a.Annotations)
	}
	if a.GeneratorURL != "https://monitoring.service.com" {
		t.Errorf("client_url: %q", a.GeneratorURL)
	}
}

func TestPagerDuty_ActionsKeysAndRejects(t *testing.T) {
	pd := PagerDuty{Now: fixedNow}
	p, err := pd.Parse([]byte(`{"routing_key":"k","dedup_key":"srv01/mysql","event_action":"resolve"}`))
	if err != nil || len(p.Alerts) != 1 || p.Alerts[0].Status != "resolved" || p.Alerts[0].Fingerprint != "pagerduty:srv01/mysql" {
		t.Fatalf("resolve: %v %+v", err, p)
	}
	p, err = pd.Parse([]byte(`{"routing_key":"k","dedup_key":"srv01/mysql","event_action":"acknowledge"}`))
	if err != nil || len(p.Alerts) != 0 {
		t.Fatalf("acknowledge should be accepted and ignored: %v %+v", err, p)
	}

	// No dedup_key: a stable hash, the same on a retry.
	noKey := mutateJSON(t, readFixture(t, "pagerduty_events_v2.json"), func(m map[string]any) { delete(m, "dedup_key") })
	p1, _ := pd.Parse(noKey)
	p2, _ := pd.Parse(noKey)
	if fp := p1.Alerts[0].Fingerprint; !strings.HasPrefix(fp, "pagerduty:") || fp != p2.Alerts[0].Fingerprint {
		t.Errorf("fingerprint without dedup_key not stable: %s / %s", fp, p2.Alerts[0].Fingerprint)
	}

	keyed := PagerDuty{Cfg: config.PagerDutySourceConfig{RoutingKeys: []string{"e93facc04764012d7bfb002500d5d1a6"}}}
	if _, err := keyed.Parse(readFixture(t, "pagerduty_events_v2.json")); err != nil {
		t.Errorf("allowed routing key refused: %v", err)
	}
	other := mutateJSON(t, readFixture(t, "pagerduty_events_v2.json"), func(m map[string]any) { m["routing_key"] = "x" })
	if _, err := keyed.Parse(other); HTTPStatus(err) != http.StatusForbidden {
		t.Errorf("unknown routing key: want 403, got %v", err)
	}

	for name, b := range map[string][]byte{
		"no source":           mutateJSON(t, readFixture(t, "pagerduty_events_v2.json"), func(m map[string]any) { delete(obj(m, "payload"), "source") }),
		"no payload":          mutateJSON(t, readFixture(t, "pagerduty_events_v2.json"), func(m map[string]any) { delete(m, "payload") }),
		"resolve without key": []byte(`{"routing_key":"k","event_action":"resolve"}`),
		"change event":        []byte(`{"routing_key":"k","payload":{"summary":"deploy","source":"ci"}}`),
		"bad json":            []byte("{"),
	} {
		if _, err := pd.Parse(b); err == nil || HTTPStatus(err) != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %v", name, err)
		}
	}
}

func pdSign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// pagerduty_v3_incident_triggered.json follows the incident webhook
// payload in https://developer.pagerduty.com/docs/webhooks-v3-overview
// (event envelope + incident data; ids/timestamps illustrative). The
// signature scheme is from
// https://developer.pagerduty.com/docs/verifying-webhook-signatures.
func TestPagerDutyV3_SignatureAndParse(t *testing.T) {
	const secret = "test-secret-not-real" // leakcheck:allow
	src := PagerDutyV3{Cfg: config.PagerDutyV3SourceConfig{SigningSecrets: []string{"old-secret", secret}}}
	body := readFixture(t, "pagerduty_v3_incident_triggered.json")

	h := http.Header{}
	h.Set("X-PagerDuty-Signature", pdSign("rotated-away", body)+","+pdSign(secret, body))
	if err := src.VerifySignature(h, body); err != nil {
		t.Errorf("one of two signatures matching a secret should pass: %v", err)
	}
	for name, sig := range map[string]string{
		"missing":       "",
		"wrong secret":  pdSign("nope", body),
		"other body":    pdSign(secret, append(body, ' ')),
		"no prefix":     strings.TrimPrefix(pdSign(secret, body), "v1="),
		"other version": "v2=" + strings.TrimPrefix(pdSign(secret, body), "v1="),
	} {
		h := http.Header{}
		if sig != "" {
			h.Set("X-PagerDuty-Signature", sig)
		}
		if err := src.VerifySignature(h, body); HTTPStatus(err) != http.StatusForbidden {
			t.Errorf("%s: want 403, got %v", name, err)
		}
	}

	p, err := src.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	a := p.Alerts[0]
	if a.Status != "firing" || a.Labels["alertname"] != "A little bump in the road" || a.Labels["pagerduty_service"] != "API Service" ||
		a.Labels["urgency"] != "high" || a.Labels["priority"] != "P1" || a.Fingerprint != "pagerduty-v3:PGR0VU2" || a.StartsAt != "2026-12-07T03:21:01Z" {
		t.Errorf("v3 alert: %+v", a)
	}
	if _, _, ok := a.AffectedIdentity(); ok {
		t.Errorf("a v3 incident carries no host by default: %v", a.Labels)
	}

	resolved := mutateJSON(t, body, func(m map[string]any) { obj(m, "event")["event_type"] = "incident.resolved" })
	if p, err := src.Parse(resolved); err != nil || p.Alerts[0].Status != "resolved" || p.Alerts[0].Fingerprint != "pagerduty-v3:PGR0VU2" {
		t.Errorf("resolved: %v %+v", err, p)
	}
	for _, et := range []string{"incident.acknowledged", "incident.annotated", "pagey.ping"} {
		b := mutateJSON(t, body, func(m map[string]any) { obj(m, "event")["event_type"] = et })
		if p, err := src.Parse(b); err != nil || len(p.Alerts) != 0 {
			t.Errorf("%s should be ignored: %v %+v", et, err, p)
		}
	}
	mapped := PagerDutyV3{Cfg: config.PagerDutyV3SourceConfig{SourceOverrides: config.SourceOverrides{Labels: map[string]string{"host": "event.data.service.summary"}}}}
	if p, _ := mapped.Parse(body); p.Alerts[0].Labels["host"] != "API Service" {
		t.Errorf("v3 labels override: %v", p.Alerts[0].Labels)
	}
	if _, err := src.Parse([]byte(`{"event":{}}`)); err == nil {
		t.Errorf("empty event_type should be rejected")
	}
}

func TestParseLooseTime(t *testing.T) {
	for _, s := range []string{"2026-12-07T03:20:46.138+0000", "2026-12-07T03:20:46Z", "2026-12-07T03:20:46.1234567Z", "2026-12-07T11:20:46+08:00", "2026-12-07T03:20:46+0000"} {
		got, err := parseLooseTime(s)
		if err != nil || got.Format("2006-01-02T15:04:05") != "2026-12-07T03:20:46" {
			t.Errorf("%s: %v %v", s, got, err)
		}
	}
	if _, err := parseLooseTime("yesterday"); err == nil {
		t.Error("garbage should not parse")
	}
}
