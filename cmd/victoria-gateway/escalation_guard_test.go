package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/i18n"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
	"github.com/gordonwei/victoria-gateway/pkg/notify"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

const escalateReply = `{"summary":"local guess","confidence":"low","escalate":true,"reason":"unsure"}`

// guardChain is a two-step legacy chain: "costly" only for Alertmanager
// alerts, then "cheap" for anyone. Each target counts its calls.
type guardChain struct {
	costlyCalls, cheapCalls int
	steps                   []escalationStep
}

func newGuardChain(t *testing.T, costlySources, cheapSources []string) *guardChain {
	t.Helper()
	g := &guardChain{}
	costly := countingCloud(t, "costly answer", http.StatusOK, &g.costlyCalls)
	cheap := countingCloud(t, "cheap answer", http.StatusOK, &g.cheapCalls)
	t.Cleanup(costly.Close)
	t.Cleanup(cheap.Close)
	g.steps = []escalationStep{
		{display: "costly", llm: anthropicAt(costly.URL), allowedSources: costlySources},
		{name: "cloud_fallbacks[0]", display: "cheap", llm: anthropicAt(cheap.URL), allowedSources: cheapSources},
	}
	return g
}

func guardHandler(t *testing.T, localReply string, chain *guardChain) (*handler, *fakeAuditLogger) {
	t.Helper()
	lokiSrv := newFakeLoki(t)
	t.Cleanup(lokiSrv.Close)
	llmSrv := newFakeLLM(t, localReply)
	t.Cleanup(llmSrv.Close)
	h := newTestHandler(t, lokiSrv.URL, llmSrv.URL)
	h.legacyEscalations = chain.steps
	h.metrics = &metrics.Counters{}
	a := &fakeAuditLogger{}
	h.audit = a
	return h, a
}

func alertFrom(source string) aiops.Alert {
	a := testAlert()
	a.Source = source
	return a
}

// ── allowed_sources ─────────────────────────────────────────────────

func TestAlertSourceID(t *testing.T) {
	for in, want := range map[string]string{
		"alertmanager":   "alertmanager",
		"grafana":        "grafana",
		"generic/zabbix": "generic:zabbix",
	} {
		if got := alertSourceID(in); got != want {
			t.Errorf("alertSourceID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitBySource(t *testing.T) {
	steps := []escalationStep{
		{display: "a", allowedSources: []string{"alertmanager"}},
		{display: "b"},
		{display: "c", allowedSources: []string{"grafana", "generic:zabbix"}},
	}
	cases := map[string]struct{ allowed, denied string }{
		"alertmanager":   {"a,b", "c"},
		"grafana":        {"b,c", "a"},
		"generic:zabbix": {"b,c", "a"},
		"generic:other":  {"b", "a,c"},
		"":               {"b", "a,c"}, // unknown source: only unrestricted steps
	}
	for src, want := range cases {
		allowed, denied := splitBySource(steps, src)
		if got := stepDisplays(allowed); got != want.allowed {
			t.Errorf("source %q allowed = %q, want %q", src, got, want.allowed)
		}
		if got := stepDisplays(denied); got != want.denied {
			t.Errorf("source %q denied = %q, want %q", src, got, want.denied)
		}
	}
}

func TestAllowedSources_UnsetChangesNothing(t *testing.T) {
	chain := newGuardChain(t, nil, nil)
	h, a := guardHandler(t, escalateReply, chain)
	res := h.summarizeOne(alertFrom("generic:zabbix"))
	if res.AnalyzedBy != "cloud" || res.EscalatedTo != "costly" || chain.costlyCalls != 1 || chain.cheapCalls != 0 {
		t.Fatalf("res = %+v costly=%d cheap=%d, want the first target as before", res, chain.costlyCalls, chain.cheapCalls)
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.trigger" {
		t.Errorf("audit = %s, want only escalation.trigger", got)
	}
	if res.note != "" {
		t.Errorf("note = %q, want none", res.note)
	}
	if strings.Contains(scrape(t, h.metrics), "victoria_gateway_escalation_source_denied_total{") {
		t.Error("source_denied counted with no allowed_sources configured")
	}
}

func TestAllowedSources_DeniedStepIsSkippedForTheNext(t *testing.T) {
	chain := newGuardChain(t, []string{"alertmanager"}, nil)
	h, a := guardHandler(t, escalateReply, chain)

	res := h.summarizeOne(alertFrom("generic:zabbix"))

	if res.AnalyzedBy != "cloud" || res.EscalatedTo != "cheap" || res.Summary != "cheap answer" {
		t.Fatalf("res = %+v, want the cheap target's answer", res)
	}
	if chain.costlyCalls != 0 || chain.cheapCalls != 1 {
		t.Errorf("calls costly=%d cheap=%d, want 0/1", chain.costlyCalls, chain.cheapCalls)
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.source_denied,escalation.trigger" {
		t.Fatalf("audit = %s", got)
	}
	e := a.entries[0]
	if e.Actor != "system" || e.Target != "alertname=cpu_high host=test-host" {
		t.Errorf("entry = %+v", e)
	}
	wantContains(t, "detail", e.Detail, `reason="local model requested escalation: unsure"`, `source="generic:zabbix"`, `targets="costly"`)
	wantContains(t, "metrics", scrape(t, h.metrics), `victoria_gateway_escalation_source_denied_total{target="costly"} 1`)
}

func TestAllowedSources_AllowedSourceUsesFirstTarget(t *testing.T) {
	chain := newGuardChain(t, []string{"alertmanager"}, nil)
	h, a := guardHandler(t, escalateReply, chain)
	res := h.summarizeOne(alertFrom("alertmanager"))
	if res.EscalatedTo != "costly" || chain.cheapCalls != 0 {
		t.Fatalf("res = %+v cheap=%d", res, chain.cheapCalls)
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.trigger" {
		t.Errorf("audit = %s", got)
	}
}

func TestAllowedSources_NothingAllowedStaysLocal(t *testing.T) {
	chain := newGuardChain(t, []string{"alertmanager"}, []string{"alertmanager", "grafana"})
	h, a := guardHandler(t, escalateReply, chain)

	res := h.summarizeOne(alertFrom("generic:zabbix"))

	if res.AnalyzedBy != "local" || res.Summary != "local guess" || res.Error != "" {
		t.Fatalf("res = %+v, want the local result", res)
	}
	if chain.costlyCalls+chain.cheapCalls != 0 {
		t.Errorf("a target was called")
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.source_denied" {
		t.Fatalf("audit = %s", got)
	}
	wantContains(t, "detail", a.entries[0].Detail, `targets="costly,cheap"`)
	out := scrape(t, h.metrics)
	wantContains(t, "metrics", out, `victoria_gateway_escalation_source_denied_total{target="costly"} 1`, `victoria_gateway_escalation_source_denied_total{target="cheap"} 1`)
	if res.note != "" {
		t.Errorf("note = %q; allowed_sources adds no notification note", res.note)
	}
}

func TestAllowedSources_UnknownSourceOnlyGetsUnrestrictedTargets(t *testing.T) {
	// An alert with no recorded source (an outbox row from before this
	// field existed) must not pass a restriction.
	chain := newGuardChain(t, []string{"alertmanager"}, nil)
	h, a := guardHandler(t, escalateReply, chain)
	res := h.summarizeOne(alertFrom(""))
	if res.EscalatedTo != "cheap" || chain.costlyCalls != 0 {
		t.Fatalf("res = %+v costly=%d", res, chain.costlyCalls)
	}
	wantContains(t, "detail", a.entries[0].Detail, `source="unknown"`)
}

func TestAllowedSources_AlwaysCloud(t *testing.T) {
	chain := newGuardChain(t, []string{"alertmanager"}, nil)
	h, a := guardHandler(t, `{"summary":"local","confidence":"high","escalate":false,"reason":"x"}`, chain)
	h.escalation = config.EscalationConfig{AlwaysCloud: []string{"cpu_high"}}

	res := h.summarizeOne(alertFrom("grafana"))
	if res.EscalatedTo != "cheap" || chain.costlyCalls != 0 {
		t.Fatalf("res = %+v costly=%d, want always_cloud to land on cheap", res, chain.costlyCalls)
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.source_denied,escalation.trigger" {
		t.Errorf("audit = %s", got)
	}

	chain.steps[1].allowedSources = []string{"alertmanager"}
	h.legacyEscalations = chain.steps
	a.entries = nil
	res = h.summarizeOne(alertFrom("grafana"))
	if res.AnalyzedBy != "local" || res.Summary != "local" || chain.cheapCalls != 1 {
		t.Fatalf("res = %+v cheap=%d, want local only once nothing is allowed", res, chain.cheapCalls)
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.source_denied" {
		t.Errorf("audit = %s, want one source_denied and no second escalation attempt", got)
	}
}

func TestAllowedSources_CloudOnlyErrorsWhenNothingAllowed(t *testing.T) {
	chain := newGuardChain(t, []string{"alertmanager"}, []string{"alertmanager"})
	h, _ := guardHandler(t, escalateReply, chain)
	h.summarizer = nil
	res := h.summarizeOne(alertFrom("generic:zabbix"))
	if !strings.Contains(res.Error, `source "generic:zabbix" is not allowed to use any escalation target`) || !strings.Contains(res.Error, "no local summarizer") {
		t.Fatalf("res = %+v", res)
	}
	if chain.costlyCalls+chain.cheapCalls != 0 {
		t.Error("a target was called")
	}
}

func TestAllowedSources_LocalUnavailable(t *testing.T) {
	chain := newGuardChain(t, []string{"alertmanager"}, []string{"alertmanager"})
	h, a := guardHandler(t, escalateReply, chain)
	down := newDownLLM(t)
	h.summarizer = buildSummarizer(config.LLMConfig{Endpoint: down.URL, Model: "m"})
	res := h.summarizeOne(alertFrom("grafana"))
	if !strings.Contains(res.Error, "cloud escalation skipped: source \"grafana\" is not allowed") {
		t.Fatalf("res = %+v", res)
	}
	wantContains(t, "detail", a.entries[0].Detail, `reason="local LLM unavailable"`)
}

func TestAllowedSources_HybridRouteBuildCarriesThem(t *testing.T) {
	cfg := hybridTestConfig()
	cfg.EscalationTargets["aws"].AllowedSources = []string{"alertmanager"}
	r, err := buildHybridRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	aws := r.pick(map[string]string{"cloud": "aws"})
	if got := aws.escalations[0].allowedSources; len(got) != 1 || got[0] != "alertmanager" {
		t.Errorf("aws step allowedSources = %v", got)
	}
	if def := r.pick(map[string]string{}); def.escalations[0].allowedSources != nil {
		t.Errorf("default step should be unrestricted, got %v", def.escalations[0].allowedSources)
	}
}

func TestAllowedSources_LegacyBuildCarriesThem(t *testing.T) {
	cfg := &config.Config{
		Cloud:          &config.CloudConfig{Provider: "anthropic", APIKey: "k", Model: "m", AllowedSources: []string{"alertmanager"}},
		CloudFallbacks: []*config.CloudConfig{{Provider: "anthropic", APIKey: "k", Model: "m"}},
	}
	steps, err := buildLegacyEscalations(cfg, anthropicAt("http://x"))
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 || len(steps[0].allowedSources) != 1 || steps[1].allowedSources != nil {
		t.Errorf("steps = %+v", steps)
	}
}

func TestAllowedSources_TelegramButtonUsesAllowedTargetsOnly(t *testing.T) {
	local := `{"summary":"local","confidence":"high","escalate":false,"reason":"x"}`
	chain := newGuardChain(t, []string{"alertmanager"}, nil)
	h, _ := guardHandler(t, local, chain)
	h.tgActions = &telegramActions{}

	res := h.summarizeOne(alertFrom("generic:zabbix"))
	if res.escInput == nil || stepDisplays(res.escInput.steps) != "cheap" {
		t.Fatalf("escInput = %+v, want only the cheap target behind the button", res.escInput)
	}

	chain.steps[1].allowedSources = []string{"alertmanager"}
	h.legacyEscalations = chain.steps
	if res := h.summarizeOne(alertFrom("generic:zabbix")); res.escInput != nil {
		t.Errorf("escInput = %+v, want no escalate button when no target allows the source", res.escInput)
	}
	if res := h.summarizeOne(alertFrom("alertmanager")); res.escInput == nil || len(res.escInput.steps) != 2 {
		t.Errorf("alertmanager alert should keep the full chain behind the button, got %+v", res.escInput)
	}
}

func TestAlertSource_SurvivesOutboxEncoding(t *testing.T) {
	b, err := json.Marshal(alertFrom("generic:zabbix"))
	if err != nil {
		t.Fatal(err)
	}
	var back aiops.Alert
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Source != "generic:zabbix" {
		t.Errorf("Source after round trip = %q", back.Source)
	}
	b, _ = json.Marshal(testAlert())
	if strings.Contains(string(b), "victoria_gateway_source") {
		t.Errorf("an alert without a source should encode exactly as before: %s", b)
	}
}

// Through the real webhook endpoints: the source comes from the endpoint
// the alert arrived on, never from the body.
func TestAllowedSources_ThroughWebhooks(t *testing.T) {
	chain := newGuardChain(t, []string{"alertmanager"}, nil)
	h, a := guardHandler(t, escalateReply, chain)
	mux := alertSourcesMux(h, testSources())

	// Grafana: the costly target is alertmanager-only, so cheap answers.
	rec := post(mux, "/webhook/grafana", grafanaHostPayload)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"escalated_to":"cheap"`) {
		t.Fatalf("grafana: %d %s", rec.Code, rec.Body.String())
	}
	// Generic: same.
	rec = post(mux, "/webhook/generic/zabbix", `{"event":{"status":"PROBLEM"},"trigger":{"name":"disk_full"},"host":{"name":"test-host"}}`)
	if !strings.Contains(rec.Body.String(), `"escalated_to":"cheap"`) {
		t.Fatalf("generic: %s", rec.Body.String())
	}
	// Alertmanager, with a body that claims to be a generic source: the
	// claim is overwritten, so it still gets the alertmanager-only target.
	body := strings.Replace(string(validAlertmanagerPayload(t)), `"labels"`, `"victoria_gateway_source":"generic:zabbix","labels"`, 1)
	if !strings.Contains(body, `"victoria_gateway_source"`) {
		t.Fatal("fixture: could not inject the spoofed source")
	}
	rec = post(mux, "/webhook/alertmanager", body)
	if !strings.Contains(rec.Body.String(), `"escalated_to":"costly"`) {
		t.Fatalf("alertmanager: %s", rec.Body.String())
	}
	if chain.costlyCalls != 1 || chain.cheapCalls != 2 {
		t.Errorf("calls costly=%d cheap=%d, want 1/2", chain.costlyCalls, chain.cheapCalls)
	}
	var denied []string
	for _, e := range a.entries {
		if e.Action == "escalation.source_denied" {
			denied = append(denied, e.Detail)
		}
	}
	if len(denied) != 2 || !strings.Contains(denied[0], `source="grafana"`) || !strings.Contains(denied[1], `source="generic:zabbix"`) {
		t.Errorf("source_denied details = %v", denied)
	}
}

// ── escalation.skip_if_recently_confirmed ───────────────────────────

// recentStore is a RAG store that can answer LatestConfirmedSince.
type recentStore struct {
	*fakeRAGStore
	mu       sync.Mutex
	rec      rag.Record
	found    bool
	err      error
	calls    int
	gotName  string
	gotHost  string
	gotSince time.Time
}

func (s *recentStore) LatestConfirmedSince(_ context.Context, alertName, host string, since time.Time) (rag.Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.gotName, s.gotHost, s.gotSince = alertName, host, since
	return s.rec, s.found, s.err
}

func confirmedHandler(t *testing.T, localReply string, store *recentStore) (*handler, *fakeAuditLogger, *guardChain) {
	t.Helper()
	chain := newGuardChain(t, nil, nil)
	h, a := guardHandler(t, localReply, chain)
	h.rag = store // no embedder: retrieval and capture stay off
	h.escalation = config.EscalationConfig{SkipIfRecentlyConfirmed: &config.SkipIfRecentlyConfirmedConfig{WithinHours: 6}}
	return h, a, chain
}

func confirmedStore() *recentStore {
	return &recentStore{
		fakeRAGStore: &fakeRAGStore{},
		found:        true,
		rec:          rag.Record{ID: 17, AlertName: "cpu_high", Host: "test-host", Resolution: "known: exporter restarts", ConfirmedAt: time.Now().Add(-90 * time.Minute)},
	}
}

func TestSkipIfRecentlyConfirmed_ModelRequestedEscalationStaysLocal(t *testing.T) {
	store := confirmedStore()
	h, a, chain := confirmedHandler(t, escalateReply, store)
	start := time.Now()

	res := h.summarizeOne(alertFrom("grafana"))

	if res.AnalyzedBy != "local" || res.Summary != "local guess" || res.Error != "" {
		t.Fatalf("res = %+v, want the local result", res)
	}
	if chain.costlyCalls+chain.cheapCalls != 0 {
		t.Error("the cloud was called")
	}
	if store.calls != 1 || store.gotName != "cpu_high" || store.gotHost != "test-host" {
		t.Errorf("lookup calls=%d name=%q host=%q", store.calls, store.gotName, store.gotHost)
	}
	if d := start.Add(-6 * time.Hour).Sub(store.gotSince); d < -time.Minute || d > time.Minute {
		t.Errorf("since = %v, want about 6h ago", store.gotSince)
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.skipped_recently_confirmed" {
		t.Fatalf("audit = %s", got)
	}
	wantContains(t, "detail", a.entries[0].Detail, `reason="local model requested escalation: unsure"`, "confirmed_incident=17", "within_hours=6", "confirmed_at=")
	wantContains(t, "metrics", scrape(t, h.metrics), `victoria_gateway_escalation_skipped_recently_confirmed_total{route="legacy"} 1`)
	if want := "同一告警與主機在 6 小時內已由人工確認過（incident 17），這次只用本地模型分析，未升級。"; res.note != want {
		t.Errorf("note = %q, want %q", res.note, want)
	}
}

func TestSkipIfRecentlyConfirmed_AlwaysCloudStaysLocal(t *testing.T) {
	store := confirmedStore()
	h, a, chain := confirmedHandler(t, `{"summary":"local","confidence":"high","escalate":false,"reason":"x"}`, store)
	h.escalation.AlwaysCloud = []string{"cpu_high"}
	h.escalation.MaxPerHour = 1

	res := h.summarizeOne(alertFrom("alertmanager"))
	if res.AnalyzedBy != "local" || res.Summary != "local" || res.note == "" {
		t.Fatalf("res = %+v", res)
	}
	if chain.costlyCalls != 0 {
		t.Error("the cloud was called")
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.skipped_recently_confirmed" {
		t.Errorf("audit = %s", got)
	}
	// The skipped escalation did not use up max_per_hour.
	if !h.allowEscalation() {
		t.Error("a skipped escalation consumed a max_per_hour slot")
	}
}

func TestSkipIfRecentlyConfirmed_NotConfirmedEscalates(t *testing.T) {
	store := confirmedStore()
	store.found = false
	h, a, chain := confirmedHandler(t, escalateReply, store)
	res := h.summarizeOne(alertFrom("alertmanager"))
	if res.AnalyzedBy != "cloud" || chain.costlyCalls != 1 || res.note != "" {
		t.Fatalf("res = %+v", res)
	}
	if got := strings.Join(auditActions(a), ","); got != "escalation.trigger" {
		t.Errorf("audit = %s", got)
	}
}

func TestSkipIfRecentlyConfirmed_LookupErrorEscalates(t *testing.T) {
	store := confirmedStore()
	store.err = errors.New("connection refused")
	h, _, chain := confirmedHandler(t, escalateReply, store)
	if res := h.summarizeOne(alertFrom("alertmanager")); res.AnalyzedBy != "cloud" || chain.costlyCalls != 1 {
		t.Fatalf("res = %+v, want today's behavior when the lookup fails", res)
	}
}

func TestSkipIfRecentlyConfirmed_BypassEscalatesWithoutLookup(t *testing.T) {
	store := confirmedStore()
	h, _, chain := confirmedHandler(t, escalateReply, store)
	h.escalation.SkipIfRecentlyConfirmed.Bypass = []map[string]string{{"severity": "crit*"}}
	alert := alertFrom("alertmanager")
	alert.Labels["severity"] = "critical"

	res := h.summarizeOne(alert)
	if res.AnalyzedBy != "cloud" || chain.costlyCalls != 1 {
		t.Fatalf("res = %+v, want a bypassed alert to escalate", res)
	}
	if store.calls != 0 {
		t.Errorf("lookup calls = %d, want none for a bypassed alert", store.calls)
	}
}

func TestSkipIfRecentlyConfirmed_NoLookupWithoutEscalation(t *testing.T) {
	store := confirmedStore()
	h, a, _ := confirmedHandler(t, `{"summary":"local","confidence":"high","escalate":false,"reason":"x"}`, store)
	res := h.summarizeOne(alertFrom("alertmanager"))
	if store.calls != 0 || res.note != "" || len(a.entries) != 0 {
		t.Errorf("calls=%d note=%q audit=%v, want nothing for an alert that wasn't escalating", store.calls, res.note, auditActions(a))
	}
}

func TestSkipIfRecentlyConfirmed_OffMakesNoLookup(t *testing.T) {
	store := confirmedStore()
	h, _, chain := confirmedHandler(t, escalateReply, store)
	h.escalation.SkipIfRecentlyConfirmed = nil
	if res := h.summarizeOne(alertFrom("alertmanager")); res.AnalyzedBy != "cloud" || store.calls != 0 || chain.costlyCalls != 1 {
		t.Fatalf("res = %+v calls=%d", res, store.calls)
	}
}

func TestSkipIfRecentlyConfirmed_LocalUnavailable(t *testing.T) {
	store := confirmedStore()
	h, _, chain := confirmedHandler(t, escalateReply, store)
	down := newDownLLM(t)
	h.summarizer = buildSummarizer(config.LLMConfig{Endpoint: down.URL, Model: "m"})
	res := h.summarizeOne(alertFrom("alertmanager"))
	if !strings.Contains(res.Error, "cloud escalation skipped: the same alertname and host were confirmed within 6h") || res.note == "" {
		t.Fatalf("res = %+v", res)
	}
	if chain.costlyCalls != 0 {
		t.Error("the cloud was called")
	}
}

func TestSkipIfRecentlyConfirmed_TelegramButtonStillOffered(t *testing.T) {
	store := confirmedStore()
	h, _, _ := confirmedHandler(t, escalateReply, store)
	h.tgActions = &telegramActions{}
	if res := h.summarizeOne(alertFrom("alertmanager")); res.escInput == nil || len(res.escInput.steps) != 2 {
		t.Errorf("escInput = %+v, want the button kept: pressing it is a person's decision", res.escInput)
	}
}

func TestSkipIfRecentlyConfirmed_StoreWithoutLookupEscalates(t *testing.T) {
	store := confirmedStore()
	h, _, chain := confirmedHandler(t, escalateReply, store)
	h.rag = store.fakeRAGStore // a Store that can't answer the lookup
	if res := h.summarizeOne(alertFrom("alertmanager")); res.AnalyzedBy != "cloud" || chain.costlyCalls != 1 {
		t.Fatalf("res = %+v", res)
	}
}

// The repeat-flap case end to end: a Grafana alert arrives on the
// webhook, was confirmed 90 minutes ago, and the notification says why
// it stayed local.
func TestSkipIfRecentlyConfirmed_ThroughWebhookNotifies(t *testing.T) {
	for _, lang := range []string{"", i18n.EN} {
		store := confirmedStore()
		h, _, chain := confirmedHandler(t, escalateReply, store)
		h.summarizer.SetLanguage(lang)
		ch := &fakeNotifyChannel{name: "test"}
		h.notifier = newTestRouter(t, ch)

		rec := post(alertSourcesMux(h, testSources()), "/webhook/grafana", grafanaHostPayload)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"analyzed_by":"local"`) {
			t.Fatalf("lang %q: %d %s", lang, rec.Code, rec.Body.String())
		}
		if chain.costlyCalls != 0 || len(ch.sent) != 1 {
			t.Fatalf("lang %q: cloud calls=%d sent=%d", lang, chain.costlyCalls, len(ch.sent))
		}
		text := notify.FormatTelegramText(ch.sent[0])
		want := "ℹ️ 同一告警與主機在 6 小時內已由人工確認過（incident 17）"
		if lang == i18n.EN {
			want = "ℹ️ The same alert on this host was confirmed by a person within the last 6h (incident 17)"
		}
		wantContains(t, "telegram text", text, want)
	}
}

// TestSkipNoteGolden pins the note in every language. Kept out of
// testdata/lang_*.golden so those stay exactly what a default gateway
// sends.
func TestSkipNoteGolden(t *testing.T) {
	var b strings.Builder
	for _, lang := range i18n.Supported {
		store := confirmedStore()
		h, _, _ := confirmedHandler(t, escalateReply, store)
		h.summarizer.SetLanguage(lang)
		res := h.summarizeOne(alertFrom("alertmanager"))
		m := notify.Message{AlertName: "LogSourceSilent", Host: "192.0.2.6", Summary: "s", AnalyzedBy: "local", Note: res.note, Lang: lang}
		b.WriteString("===== " + lang + " telegram =====\n" + notify.FormatTelegramText(m) + "\n")
		b.WriteString("===== " + lang + " plain =====\n" + notify.FormatPlainText(m) + "\n")
		if lang == i18n.EN && i18n.HasHan(res.note) {
			t.Errorf("en note still has Chinese: %q", res.note)
		}
		if lang == i18n.ZhCN && strings.ContainsAny(res.note, "這與確認過時間對動內檢視議發歷訊斷產無據觸並應條結論資庫點擊頁單選輸錯誤權設靜狀態網誰後還關閉將會為來於經驗證詳細數線級") {
			t.Errorf("zh-CN note has Traditional characters: %q", res.note)
		}
	}
	path := filepath.Join("testdata", "skip_recently_confirmed_note.golden")
	if *updateLangGolden {
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != string(want) {
		t.Errorf("note output differs from %s:\n%s", path, b.String())
	}
}

func TestEscalationGuardNotesAndDoctor(t *testing.T) {
	cfg := &config.Config{Summarizer: config.LLMConfig{Endpoint: "http://llm"}}
	if n := escalationGuardNotes(cfg); len(n) != 0 {
		t.Errorf("notes for a config without guards = %v", n)
	}
	if c := escalationGuardChecks(cfg); len(c) != 0 {
		t.Errorf("doctor lines for a config without guards = %v", c)
	}
	cfg.EscalationTargets = map[string]*config.CloudConfig{
		"aws":     {AllowedSources: []string{"alertmanager"}},
		"default": {},
	}
	cfg.Escalation.SkipIfRecentlyConfirmed = &config.SkipIfRecentlyConfirmedConfig{WithinHours: 4, Bypass: []map[string]string{{"severity": "critical"}}}
	notes := strings.Join(escalationGuardNotes(cfg), "\n")
	wantContains(t, "notes", notes, "escalation_targets.aws.allowed_sources: only alerts from alertmanager may escalate here", "escalation.skip_if_recently_confirmed: an alert whose alertname and host a person confirmed in the last 4h stays on the local model", "1 bypass matcher set(s)")
	if strings.Contains(notes, "default") {
		t.Errorf("unrestricted target listed: %s", notes)
	}
	checks := escalationGuardChecks(cfg)
	if len(checks) != 2 || checks[0].Name != "escalation_targets.aws.allowed_sources" || checks[1].Name != "escalation.skip_if_recently_confirmed" || checks[1].Status != statusOK {
		t.Fatalf("checks = %+v", checks)
	}
	wantContains(t, "doctor detail", checks[1].Detail, "Telegram ✅ press is not stored")

	cfg.Summarizer = config.LLMConfig{}
	wantContains(t, "cloud-only notes", strings.Join(escalationGuardNotes(cfg), "\n"), "allowed_sources is set on a cloud-only gateway")
}
