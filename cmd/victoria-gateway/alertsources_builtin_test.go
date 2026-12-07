package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/alertsource"
	"github.com/gordonwei/victoria-gateway/pkg/alertsource/snstest"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

const v3Secret = "test-v3-secret-not-real" // leakcheck:allow

func builtinSources(fake *snstest.Fake) *config.AlertSourcesConfig {
	return &config.AlertSourcesConfig{
		CloudWatch:    &config.CloudWatchSourceConfig{Enabled: true, AllowedTopicARNs: []string{fake.TopicARN("vg-alarms")}},
		GCPMonitoring: &config.GCPMonitoringSourceConfig{Enabled: true},
		AzureMonitor:  &config.AzureMonitorSourceConfig{Enabled: true},
		PagerDuty: &config.PagerDutySourceConfig{Enabled: true,
			WebhooksV3: &config.PagerDutyV3SourceConfig{Enabled: true, SigningSecrets: []string{v3Secret}}},
	}
}

func useFakeSNS(t *testing.T, fake *snstest.Fake) {
	t.Helper()
	prev := newSNSVerifier
	newSNSVerifier = func() *alertsource.SNSVerifier {
		return &alertsource.SNSVerifier{HTTP: fake.Client(), Roots: fake.Roots()}
	}
	t.Cleanup(func() { newSNSVerifier = prev })
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../pkg/alertsource/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// withHost rewrites a fixture so its derived identity is the host the
// fake Loki answers for.
func withHost(t *testing.T, raw string, mutate func(map[string]any)) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	mutate(m)
	b, _ := json.Marshal(m)
	return string(b)
}

func results(t *testing.T, rec *httptest.ResponseRecorder) []alertResult {
	t.Helper()
	var out struct {
		Results []alertResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out.Results
}

func TestBuiltinSources_NotRegisteredByDefault(t *testing.T) {
	h := newTestHandler(t, "http://unused.invalid", "http://unused.invalid")
	off := &config.AlertSourcesConfig{
		CloudWatch:    &config.CloudWatchSourceConfig{Enabled: false},
		GCPMonitoring: &config.GCPMonitoringSourceConfig{},
		AzureMonitor:  &config.AzureMonitorSourceConfig{},
		PagerDuty:     &config.PagerDutySourceConfig{WebhooksV3: &config.PagerDutyV3SourceConfig{}},
	}
	for _, ac := range []*config.AlertSourcesConfig{nil, {}, off} {
		mux := alertSourcesMux(h, ac)
		for _, p := range []string{"/webhook/cloudwatch", "/webhook/gcp-monitoring", "/webhook/azure-monitor", "/webhook/pagerduty", "/webhook/pagerduty/v2/enqueue", "/webhook/pagerduty/v3"} {
			if rec := post(mux, p, `{}`); rec.Code != http.StatusNotFound {
				t.Errorf("%s: status %d, want 404 when not enabled", p, rec.Code)
			}
		}
	}
}

// Every built-in source end to end over a real HTTP server: payload in,
// alert analyzed against the fake Loki/LLM, result out.
func TestBuiltinSources_EndToEnd(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	llmSrv := newFakeLLM(t, "CPU 偏高。")
	defer llmSrv.Close()
	h := newTestHandler(t, lokiSrv.URL, llmSrv.URL)
	fake := snstest.New(t, "us-east-1")
	useFakeSNS(t, fake)
	srv := httptest.NewServer(alertSourcesMux(h, builtinSources(fake)))
	defer srv.Close()

	send := func(path, body string, hdr map[string]string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	alarm := withHost(t, fixture(t, "cloudwatch_alarm.json"), func(m map[string]any) {
		m["Trigger"].(map[string]any)["Dimensions"] = []map[string]string{{"name": "InstanceId", "value": "test-host"}}
	})
	gcp := withHost(t, fixture(t, "gcp_monitoring_official.json"), func(m map[string]any) {
		in := m["incident"].(map[string]any)
		in["state"] = "open"
		in["resource_display_name"] = "test-host"
	})
	azure := withHost(t, fixture(t, "azure_common_official.json"), func(m map[string]any) {
		e := m["data"].(map[string]any)["essentials"].(map[string]any)
		e["monitorCondition"] = "Fired"
		e["configurationItems"] = []string{"test-host"}
	})
	pd := withHost(t, fixture(t, "pagerduty_events_v2.json"), func(m map[string]any) {
		m["payload"].(map[string]any)["source"] = "test-host"
	})
	pdV3 := fixture(t, "pagerduty_v3_incident_triggered.json")
	mac := hmac.New(sha256.New, []byte(v3Secret))
	mac.Write([]byte(pdV3))

	for _, tc := range []struct {
		path, body string
		hdr        map[string]string
		wantHost   string
		wantErr    string
	}{
		{"/webhook/cloudwatch", string(snstest.Body(fake.Notification(fake.TopicARN("vg-alarms"), "", alarm, "2"))), nil, "test-host", ""},
		{"/webhook/gcp-monitoring", gcp, nil, "test-host", ""},
		{"/webhook/azure-monitor", azure, nil, "test-host", ""},
		{"/webhook/pagerduty", pd, nil, "test-host", ""},
		// A v3 incident has no host unless mapped: accepted, error entry.
		{"/webhook/pagerduty/v3", pdV3, map[string]string{"X-PagerDuty-Signature": "v1=" + hex.EncodeToString(mac.Sum(nil))}, "", "neither"},
	} {
		code, body := send(tc.path, tc.body, tc.hdr)
		if code != http.StatusOK {
			t.Errorf("%s: status %d body %s", tc.path, code, body)
			continue
		}
		var out struct {
			Results []alertResult `json:"results"`
		}
		_ = json.Unmarshal([]byte(body), &out)
		if len(out.Results) != 1 {
			t.Errorf("%s: results %s", tc.path, body)
			continue
		}
		r := out.Results[0]
		if r.Host != tc.wantHost || (tc.wantErr == "" && r.Error != "") || (tc.wantErr != "" && !strings.Contains(r.Error, tc.wantErr)) {
			t.Errorf("%s: result %+v", tc.path, r)
		}
	}

	// Resend of the PagerDuty trigger is a dedup hit; its resolve clears
	// it so the next trigger is analyzed again.
	if _, body := send("/webhook/pagerduty/v2/enqueue", pd, nil); strings.Contains(body, "test-host") {
		t.Errorf("retry should be deduped: %s", body)
	}
	if code, _ := send("/webhook/pagerduty", `{"routing_key":"k","dedup_key":"srv01/mysql","event_action":"resolve"}`, nil); code != http.StatusOK {
		t.Errorf("resolve: %d", code)
	}
	if _, body := send("/webhook/pagerduty", pd, nil); !strings.Contains(body, `"host":"test-host"`) {
		t.Errorf("trigger after resolve should be analyzed: %s", body)
	}
}

func TestBuiltinSources_SNSHandshakeAndRefusals(t *testing.T) {
	h := newTestHandler(t, "http://unused.invalid", "http://unused.invalid")
	fake := snstest.New(t, "us-east-1")
	useFakeSNS(t, fake)
	mux := alertSourcesMux(h, builtinSources(fake))

	rec := post(mux, "/webhook/cloudwatch", string(snstest.Body(fake.Confirmation("SubscriptionConfirmation", fake.TopicARN("vg-alarms")))))
	if rec.Code != http.StatusOK || len(results(t, rec)) != 0 {
		t.Fatalf("confirmation: %d %s", rec.Code, rec.Body.String())
	}
	if reqs := fake.Requests(); len(reqs) != 2 || !strings.Contains(reqs[1], "ConfirmSubscription") {
		t.Errorf("SubscribeURL not visited: %v", reqs)
	}

	rec = post(mux, "/webhook/cloudwatch", string(snstest.Body(fake.Confirmation("SubscriptionConfirmation", fake.TopicARN("not-ours")))))
	if rec.Code != http.StatusForbidden {
		t.Errorf("foreign topic: %d %s", rec.Code, rec.Body.String())
	}

	m := fake.Notification(fake.TopicARN("vg-alarms"), "", fixture(t, "cloudwatch_alarm.json"), "1")
	m["SigningCertURL"] = "https://sns.us-east-1.amazonaws.com.attacker.example/cert.pem"
	fake.Sign(m)
	rec = post(mux, "/webhook/cloudwatch", string(snstest.Body(m)))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "refusing to fetch") {
		t.Errorf("off-host SigningCertURL: %d %s", rec.Code, rec.Body.String())
	}
	for _, r := range fake.Requests() {
		if strings.Contains(r, "attacker") {
			t.Errorf("fetched %s", r)
		}
	}

	m = fake.Notification(fake.TopicARN("vg-alarms"), "", fixture(t, "cloudwatch_alarm.json"), "2")
	m["Message"] = strings.Replace(m["Message"], "web-1 CPU high", "web-2 CPU high", 1)
	if rec := post(mux, "/webhook/cloudwatch", string(snstest.Body(m))); rec.Code != http.StatusForbidden {
		t.Errorf("tampered message: %d %s", rec.Code, rec.Body.String())
	}
}

func TestBuiltinSources_AuthAndSignature(t *testing.T) {
	h := newTestHandler(t, "http://unused.invalid", "http://unused.invalid")
	fake := snstest.New(t, "us-east-1")
	useFakeSNS(t, fake)
	mux := alertSourcesMux(h, builtinSources(fake))

	// v3 without a valid signature: 403 before anything is parsed.
	body := fixture(t, "pagerduty_v3_incident_triggered.json")
	req := httptest.NewRequest(http.MethodPost, "/webhook/pagerduty/v3", strings.NewReader(body))
	req.Header.Set("X-PagerDuty-Signature", "v1=00")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("bad v3 signature: %d %s", rec.Code, rec.Body.String())
	}

	h.webhookAuth = &config.WebhookAuthConfig{Username: "am", Password: "s3cret"}
	for _, p := range []string{"/webhook/cloudwatch", "/webhook/gcp-monitoring", "/webhook/azure-monitor", "/webhook/pagerduty", "/webhook/pagerduty/v3"} {
		rec := post(mux, p, `{}`)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s without credentials: %d (Cloud Monitoring needs the 401 challenge)", p, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/webhook/gcp-monitoring", strings.NewReader(`{"incident":{"state":"weird","policy_name":"p"}}`))
	req.SetBasicAuth("am", "s3cret")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("authenticated bad body: %d, want 400", rec.Code)
	}
	if rec := post(mux, "/webhook/azure-monitor", strings.Repeat("x", maxWebhookBodyBytes+10)); rec.Code != http.StatusUnauthorized {
		t.Errorf("oversize unauthenticated: %d", rec.Code)
	}
	h.webhookAuth = nil
	if rec := post(mux, "/webhook/azure-monitor", strings.Repeat("x", maxWebhookBodyBytes+10)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize: %d, want 413", rec.Code)
	}
}

func TestDoctor_ListsAlertSources(t *testing.T) {
	if got := alertSourceChecks(&config.Config{}); len(got) != 0 {
		t.Errorf("no alert_sources: want no lines, got %+v", got)
	}
	fake := snstest.New(t, "us-east-1")
	cfg := &config.Config{AlertSources: builtinSources(fake), WebhookAuth: &config.WebhookAuthConfig{Username: "u", Password: "p"}}
	cfg.AlertSources.PagerDuty.RoutingKeys = []string{"routing-key-not-real"}
	var names []string
	for _, c := range alertSourceChecks(cfg) {
		names = append(names, c.Name+" | "+c.Detail)
		if c.Status != statusOK {
			t.Errorf("%s: %s", c.Name, c.Status)
		}
	}
	joined := strings.Join(names, "\n")
	for _, want := range []string{"POST /webhook/alertmanager", "POST /webhook/cloudwatch | CloudWatch via SNS; SNS signature verified, 1 allowed topic(s), INSUFFICIENT_DATA=ignore",
		"POST /webhook/gcp-monitoring", "POST /webhook/azure-monitor", "POST /webhook/pagerduty | PagerDuty Events API v2 (also /v2/enqueue); 1 allowed routing_key(s)",
		"POST /webhook/pagerduty/v3 | PagerDuty Webhooks v3; HMAC signature verified with 1 secret(s)"} {
		if !strings.Contains(joined, want) {
			t.Errorf("doctor output missing %q:\n%s", want, joined)
		}
	}
	red := newRedactor(cfg)
	if out := red.redact("key routing-key-not-real and " + v3Secret); strings.Contains(out, "routing-key-not-real") || strings.Contains(out, v3Secret) {
		t.Errorf("secrets not redacted: %s", out)
	}
}
