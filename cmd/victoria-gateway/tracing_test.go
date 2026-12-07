package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/observe"
)

func recordingTracer(t *testing.T) (trace.Tracer, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })
	return observe.Tracer(tp), rec
}

func spanAttrs(s sdktrace.ReadOnlySpan) map[string]string {
	m := map[string]string{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value.String()
	}
	return m
}

func TestProcessAlert_Tracing_LocalPath(t *testing.T) {
	loki := newFakeLoki(t)
	defer loki.Close()
	llm := newFakeLLM(t, "local answer")
	defer llm.Close()
	h := newTestHandler(t, loki.URL, llm.URL)
	tracer, rec := recordingTracer(t)
	h.tracer = tracer

	res := h.processAlert(testAlert())
	if res.Error != "" {
		t.Fatalf("res.Error = %q", res.Error)
	}

	spans := rec.Ended()
	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range spans {
		byName[s.Name()] = s
	}
	root, ok := byName["alert"]
	if !ok {
		t.Fatalf("no alert span; got %d spans", len(spans))
	}
	for _, name := range []string{"logs.query", "metrics.attach", "rag.retrieve", "llm.local", "notify"} {
		s, ok := byName[name]
		if !ok {
			t.Errorf("missing span %q", name)
			continue
		}
		if s.Parent().SpanID() != root.SpanContext().SpanID() || s.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("span %q is not a child of the alert span", name)
		}
	}
	if _, ok := byName["llm.escalation"]; ok {
		t.Error("local-only analysis must not record an escalation span")
	}
	a := spanAttrs(root)
	if a["alert.name"] != testAlert().Labels["alertname"] || a["vg.analyzed_by"] != "local" {
		t.Errorf("alert span attributes = %v", a)
	}
	if got := spanAttrs(byName["logs.query"])["logs.count"]; got != "1" {
		t.Errorf("logs.count = %q, want 1", got)
	}
}

func TestProcessAlert_Tracing_Escalation(t *testing.T) {
	var calls int
	cloud := countingCloud(t, "cloud answer", http.StatusOK, &calls)
	h := newCloudOnlyHandler(t, cloud.URL, 0)
	tracer, rec := recordingTracer(t)
	h.tracer = tracer

	res := h.processAlert(testAlert())
	if res.AnalyzedBy != "cloud" {
		t.Fatalf("res = %+v", res)
	}
	var esc sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == "llm.escalation" {
			esc = s
		}
	}
	if esc == nil {
		t.Fatal("no llm.escalation span")
	}
	a := spanAttrs(esc)
	if a["vg.escalation.target"] != "anthropic" || a["vg.escalation.reason"] == "" {
		t.Errorf("escalation span attributes = %v", a)
	}
}

// Without tracing configured the handler uses the no-op tracer: nothing
// is recorded and nothing panics on a handler built without one.
func TestProcessAlert_NoTracer(t *testing.T) {
	loki := newFakeLoki(t)
	defer loki.Close()
	llm := newFakeLLM(t, "local answer")
	defer llm.Close()
	h := newTestHandler(t, loki.URL, llm.URL)
	if res := h.processAlert(testAlert()); res.Error != "" {
		t.Fatalf("res.Error = %q", res.Error)
	}
}

func TestObservabilityChecks(t *testing.T) {
	if got := observabilityChecks(&config.Config{}); len(got) != 0 {
		t.Errorf("nothing set should add no doctor lines, got %v", got)
	}
	var gotPath, gotCT, gotKey string
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotCT, gotKey = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("x-api-key")
	}))
	defer ok.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-api-key=REPLACE-test")
	got := observabilityChecks(&config.Config{LogFormat: "json", Tracing: &config.TracingConfig{Enabled: true, Endpoint: ok.URL}})
	if len(got) != 2 || got[0].Status != statusOK || got[1].Status != statusOK {
		t.Fatalf("checks = %+v", got)
	}
	if gotPath != "/v1/traces" || gotCT != "application/x-protobuf" || gotKey != "REPLACE-test" {
		t.Errorf("probe sent path=%q ct=%q key=%q", gotPath, gotCT, gotKey)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer bad.Close()
	got = observabilityChecks(&config.Config{Tracing: &config.TracingConfig{Enabled: true, Endpoint: bad.URL}})
	if len(got) != 1 || got[0].Status != statusFail {
		t.Errorf("401 collector: %+v", got)
	}
}
