package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
)

// countingLocal is a local OpenAI-compatible model that counts chat calls
// (the /v1/models health probe isn't counted) and answers with reply.
func countingLocal(t *testing.T, reply string, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			calls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":    []map[string]string{{"id": "test-model"}},
			"choices": []map[string]any{{"message": map[string]string{"content": reply}}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

const confidentLocal = `{"summary":"local answer","confidence":"high","escalate":false,"reason":"clear"}`

// ── always_cloud: cloud first, local as the fallback ───────────────

func TestSummarizeOne_AlwaysCloud_SkipsLocal(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	var localCalls atomic.Int32
	local := countingLocal(t, confidentLocal, &localCalls)
	var cloudCalls int
	cloud := countingCloud(t, "cloud answer", http.StatusOK, &cloudCalls)

	h := newTestHandler(t, lokiSrv.URL, local.URL)
	h.cloud = anthropicAt(cloud.URL)
	h.escalation = config.EscalationConfig{AlwaysCloud: []string{"CPU_HIGH"}, MaxPerHour: 5}
	h.metrics = &metrics.Counters{}
	logs := captureLog(t)

	res := h.summarizeOne(testAlert())
	if res.AnalyzedBy != "cloud" || res.Summary != "cloud answer" || res.Error != "" {
		t.Fatalf("res = %+v, want the cloud answer", res)
	}
	if n := localCalls.Load(); n != 0 {
		t.Errorf("local model called %d times, want 0 for an always_cloud alert", n)
	}
	if cloudCalls != 1 || h.escalationCount != 1 {
		t.Errorf("cloud calls = %d, escalationCount = %d, want 1/1", cloudCalls, h.escalationCount)
	}
	wantContains(t, "log", logs(), `escalated to cloud (alertname "cpu_high" is in the always_cloud escalation list)`)
	m := scrape(t, h.metrics)
	wantContains(t, "metrics", m, `victoria_gateway_escalations_total{target="anthropic"} 1`)
	if strings.Contains(m, "victoria_gateway_local_llm_duration_seconds_count 1") {
		t.Errorf("local duration observed although the local model never ran:\n%s", m)
	}
}

func TestSummarizeOne_AlwaysCloud_CloudFails_FallsBackToLocal(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	var localCalls atomic.Int32
	local := countingLocal(t, `{"summary":"local answer","confidence":"low","escalate":true,"reason":"unsure"}`, &localCalls)
	var cloudCalls int
	cloud := countingCloud(t, "", http.StatusInternalServerError, &cloudCalls)

	h := newTestHandler(t, lokiSrv.URL, local.URL)
	h.cloud = anthropicAt(cloud.URL)
	h.escalation = config.EscalationConfig{AlwaysCloud: []string{"cpu_high"}, MaxPerHour: 5}
	h.metrics = &metrics.Counters{}
	logs := captureLog(t)

	res := h.summarizeOne(testAlert())
	if res.AnalyzedBy != "local" || res.Summary != "local answer" || res.Error != "" {
		t.Fatalf("res = %+v, want the local fallback answer", res)
	}
	if localCalls.Load() != 1 {
		t.Errorf("local calls = %d, want 1", localCalls.Load())
	}
	// The local reply asks to escalate, but the cloud was already tried:
	// no second call and no second max_per_hour slot.
	if cloudCalls != 1 || h.escalationCount != 1 {
		t.Errorf("cloud calls = %d, escalationCount = %d, want 1/1 (no second escalation)", cloudCalls, h.escalationCount)
	}
	wantContains(t, "log", logs(), `cloud analysis failed for alert "cpu_high"`, "falling back to the local model")
	wantContains(t, "metrics", scrape(t, h.metrics), `victoria_gateway_escalation_failures_total{target="anthropic"} 1`)
}

func TestSummarizeOne_AlwaysCloud_RateLimited_StaysLocal(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	var localCalls atomic.Int32
	local := countingLocal(t, confidentLocal, &localCalls)
	var cloudCalls int
	cloud := countingCloud(t, "cloud answer", http.StatusOK, &cloudCalls)

	h := newTestHandler(t, lokiSrv.URL, local.URL)
	h.cloud = anthropicAt(cloud.URL)
	h.escalation = config.EscalationConfig{AlwaysCloud: []string{"cpu_high"}, MaxPerHour: 1}
	h.metrics = &metrics.Counters{}
	logs := captureLog(t)

	first := h.summarizeOne(testAlert())
	second := h.summarizeOne(testAlert())
	if first.AnalyzedBy != "cloud" {
		t.Fatalf("first = %+v, want cloud", first)
	}
	if second.AnalyzedBy != "local" || second.Summary != "local answer" || second.Error != "" {
		t.Fatalf("second = %+v, want the local answer once max_per_hour is used up", second)
	}
	if cloudCalls != 1 || localCalls.Load() != 1 {
		t.Errorf("cloud calls = %d, local calls = %d, want 1/1", cloudCalls, localCalls.Load())
	}
	wantContains(t, "log", logs(), "escalation.max_per_hour is already reached this hour; analyzing with the local model instead")
	wantContains(t, "metrics", scrape(t, h.metrics), `victoria_gateway_escalation_rate_limited_total{target="anthropic"} 1`)
}

// An always_cloud alert on a route with no escalation target keeps the
// old behavior: analyzed locally, counted as no-target.
func TestSummarizeOne_AlwaysCloud_NoTarget_StaysLocal(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	var localCalls atomic.Int32
	local := countingLocal(t, confidentLocal, &localCalls)

	h := newTestHandler(t, lokiSrv.URL, local.URL)
	h.escalation = config.EscalationConfig{AlwaysCloud: []string{"cpu_high"}}
	h.metrics = &metrics.Counters{}

	res := h.summarizeOne(testAlert())
	if res.AnalyzedBy != "local" || localCalls.Load() != 1 {
		t.Fatalf("res = %+v, local calls = %d", res, localCalls.Load())
	}
	wantContains(t, "metrics", scrape(t, h.metrics), `victoria_gateway_escalation_no_target_total{route="legacy"} 1`)
}

// Alerts not on always_cloud still run local first, as before.
func TestSummarizeOne_NotAlwaysCloud_LocalFirst(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	var localCalls atomic.Int32
	local := countingLocal(t, confidentLocal, &localCalls)
	var cloudCalls int
	cloud := countingCloud(t, "cloud answer", http.StatusOK, &cloudCalls)

	h := newTestHandler(t, lokiSrv.URL, local.URL)
	h.cloud = anthropicAt(cloud.URL)
	h.escalation = config.EscalationConfig{AlwaysCloud: []string{"disk_full"}}

	res := h.summarizeOne(testAlert())
	if res.AnalyzedBy != "local" || localCalls.Load() != 1 || cloudCalls != 0 {
		t.Fatalf("res = %+v, local calls = %d, cloud calls = %d", res, localCalls.Load(), cloudCalls)
	}
}

// ── cloud-only: no summarizer at all ───────────────────────────────

func newCloudOnlyHandler(t *testing.T, cloudURL string, maxPerHour int) *handler {
	t.Helper()
	lokiSrv := newFakeLoki(t)
	t.Cleanup(lokiSrv.Close)
	h := newTestHandler(t, lokiSrv.URL, "http://127.0.0.1:1")
	h.summarizer = nil
	h.cloud = anthropicAt(cloudURL)
	h.escalation = config.EscalationConfig{MaxPerHour: maxPerHour}
	h.metrics = &metrics.Counters{}
	return h
}

func TestSummarizeOne_CloudOnly_OK(t *testing.T) {
	var calls int
	cloud := countingCloud(t, "cloud answer", http.StatusOK, &calls)
	h := newCloudOnlyHandler(t, cloud.URL, 0)
	logs := captureLog(t)

	res := h.summarizeOne(testAlert())
	if res.AnalyzedBy != "cloud" || res.Summary != "cloud answer" || res.EscalatedTo != "anthropic" || res.Error != "" {
		t.Fatalf("res = %+v", res)
	}
	if calls != 1 {
		t.Errorf("cloud calls = %d, want 1", calls)
	}
	if res.escInput != nil {
		t.Error("a cloud answer must not offer the manual escalate button")
	}
	wantContains(t, "log", logs(), "escalated to cloud (no local summarizer configured (cloud-only))")
}

func TestSummarizeOne_CloudOnly_CloudFails(t *testing.T) {
	var calls int
	cloud := countingCloud(t, "", http.StatusInternalServerError, &calls)
	h := newCloudOnlyHandler(t, cloud.URL, 0)

	res := h.summarizeOne(testAlert())
	wantContains(t, "Error", res.Error, "cloud analysis (no local summarizer configured (cloud-only)) failed", "no local summarizer is configured to fall back to")
	if res.AnalyzedBy != "" {
		t.Errorf("AnalyzedBy = %q, want empty on failure", res.AnalyzedBy)
	}
	wantContains(t, "metrics", scrape(t, h.metrics), `victoria_gateway_alerts_error_total{route="legacy"} 1`)
}

func TestSummarizeOne_CloudOnly_RateLimited(t *testing.T) {
	var calls int
	cloud := countingCloud(t, "cloud answer", http.StatusOK, &calls)
	h := newCloudOnlyHandler(t, cloud.URL, 1)

	first := h.summarizeOne(testAlert())
	second := h.summarizeOne(testAlert())
	if first.AnalyzedBy != "cloud" {
		t.Fatalf("first = %+v", first)
	}
	wantContains(t, "second.Error", second.Error, "escalation.max_per_hour reached", "no local summarizer")
	if calls != 1 {
		t.Errorf("cloud calls = %d, want 1", calls)
	}
	wantContains(t, "metrics", scrape(t, h.metrics), `victoria_gateway_escalation_rate_limited_total{target="anthropic"} 1`)
}

func TestCloudOnlyLanguage(t *testing.T) {
	cloudOnly := &config.Config{Cloud: &config.CloudConfig{Provider: "bedrock"}, SummaryLanguage: "en"}
	if got := cloudOnlyLanguage(cloudOnly); got != "en" {
		t.Errorf("cloud-only en = %q", got)
	}
	cloudOnly.SummaryLanguage = "xx"
	if got := cloudOnlyLanguage(cloudOnly); got != "" {
		t.Errorf("unsupported language = %q, want default", got)
	}
	withLocal := &config.Config{Summarizer: config.LLMConfig{Endpoint: "http://llm"}, SummaryLanguage: "en"}
	if got := cloudOnlyLanguage(withLocal); got != "" {
		t.Errorf("with a summarizer = %q, want \"\" (the summarizer carries it)", got)
	}

	h := &handler{cloudOnlyLanguage: "en"}
	if h.summaryLanguage() != "en" {
		t.Errorf("summaryLanguage() = %q for a cloud-only handler", h.summaryLanguage())
	}
	if got := summarizerBanner(cloudOnly); got != "none (cloud-only)" {
		t.Errorf("banner = %q", got)
	}
}

func TestDoctor_CloudOnly(t *testing.T) {
	r := newDoctorRig(t)
	r.cfg.Summarizer = config.LLMConfig{}
	results := byCategory(runDoctorChecks(r.cfg, quick, r.env), "local model")
	if len(results) != 2 || results[0].Status != statusSkip || results[1].Status != statusWarn {
		t.Fatalf("local model = %+v, want one SKIP and one WARN", results)
	}
	wantContains(t, "warn", results[1].Detail, "no local model to fall back to")

	// With a summarizer, the old probe line is back and there's no WARN.
	r2 := newDoctorRig(t)
	for _, res := range byCategory(runDoctorChecks(r2.cfg, quick, r2.env), "local model") {
		if res.Status == statusSkip || res.Status == statusWarn {
			t.Errorf("summarizer configured but got %+v", res)
		}
	}
}
