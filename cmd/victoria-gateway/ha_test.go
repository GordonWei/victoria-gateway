package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/hastate"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
)

// Fakes for ha.go's seams. The real Postgres implementations are tested
// in pkg/hastate and, end to end, in ha_pg_test.go.

type fakeDedup struct {
	mu      sync.Mutex
	claimed map[string]bool
	calls   int
	err     error
}

func (f *fakeDedup) Claim(_ context.Context, fp string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	if f.claimed == nil {
		f.claimed = map[string]bool{}
	}
	if f.claimed[fp] {
		return false, nil
	}
	f.claimed[fp] = true
	return true, nil
}

func (f *fakeDedup) Clear(_ context.Context, fp string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return f.err
	}
	delete(f.claimed, fp)
	return nil
}

type fakeRate struct {
	mu    sync.Mutex
	used  int
	calls int
	err   error
}

func (f *fakeRate) Allow(_ context.Context, max int, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	if f.used >= max {
		return false, nil
	}
	f.used++
	return true, nil
}

type fakeWindows struct {
	mu         sync.Mutex
	set        hastate.WindowSet
	err        error
	replaceErr error
}

func (f *fakeWindows) Version(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.set.Version, f.err
}

func (f *fakeWindows) Load(context.Context) (hastate.WindowSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.set, f.err
}

func (f *fakeWindows) Replace(_ context.Context, defs, _ []config.MaintenanceWindow) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replaceErr != nil {
		return 0, f.replaceErr
	}
	f.set = hastate.WindowSet{Defs: defs, Version: f.set.Version + 1}
	return f.set.Version, nil
}

func TestHA_OffUsesMemoryOnly(t *testing.T) {
	h := &handler{escalation: config.EscalationConfig{MaxPerHour: 1}}
	if !h.claimFingerprint("fp") || h.claimFingerprint("fp") {
		t.Fatal("in-memory dedup broken")
	}
	if !h.allowEscalation() || h.allowEscalation() {
		t.Fatal("in-memory max_per_hour broken")
	}
	if ok, shared := h.haClaimFingerprint("x"); ok || shared {
		t.Fatal("haClaimFingerprint claims to be shared with ha off")
	}
	h.haRefreshWindows(context.Background()) // must be a no-op, not a panic
	h.startHA(context.Background())
	h.stopHA()
}

func TestHA_DedupIsShared(t *testing.T) {
	d := &fakeDedup{}
	h := &handler{ha: &haState{dedup: d}}
	if !h.claimFingerprint("fp") {
		t.Fatal("first claim refused")
	}
	if h.claimFingerprint("fp") {
		t.Fatal("second claim accepted")
	}
	if h.recentFP != nil {
		t.Fatal("in-memory dedup used while the shared one works")
	}
	h.clearFingerprint("fp")
	if !h.claimFingerprint("fp") {
		t.Fatal("claim after resolve refused")
	}
	if !h.claimFingerprint("") || d.calls != 4 {
		t.Fatalf("empty fingerprint must always pass without a database call (calls=%d)", d.calls)
	}
}

func TestHA_DedupFallsBackToMemory(t *testing.T) {
	d := &fakeDedup{err: errors.New("db down")}
	m := &metrics.Counters{}
	m.SetHAEnabled()
	h := &handler{ha: &haState{dedup: d}, metrics: m}
	if !h.claimFingerprint("fp") {
		t.Fatal("first claim refused while the database is down; alerts must not be dropped")
	}
	if h.claimFingerprint("fp") {
		t.Fatal("in-memory fallback didn't dedup on this replica")
	}
	if out := scrape(t, m); !strings.Contains(out, `victoria_gateway_ha_state_fallback_total{op="dedup"} 2`) {
		t.Fatalf("fallback not counted:\n%s", out)
	}
}

func TestHA_EscalationBudgetIsShared(t *testing.T) {
	r := &fakeRate{used: 1} // another replica already used one slot
	h := &handler{ha: &haState{escalation: r}, escalation: config.EscalationConfig{MaxPerHour: 2}}
	if !h.allowEscalation() {
		t.Fatal("second slot refused")
	}
	if h.allowEscalation() {
		t.Fatal("third escalation allowed over a shared max_per_hour of 2")
	}
	// Unlimited never asks the database.
	h.escalation.MaxPerHour = 0
	calls := r.calls
	if !h.allowEscalation() || r.calls != calls {
		t.Fatal("max_per_hour 0 consulted the shared counter")
	}
	// Database down: this replica's own counter takes over.
	r.err = errors.New("db down")
	h.escalation.MaxPerHour = 1
	if !h.allowEscalation() || h.allowEscalation() {
		t.Fatal("in-memory fallback didn't enforce max_per_hour")
	}
}

func TestHA_MaintenanceWindowsPutAndRefresh(t *testing.T) {
	fw := &fakeWindows{set: hastate.WindowSet{Version: 1}}
	h := &handler{ha: &haState{windows: fw, windowsVersion: 1}}
	body := `[{"name":"nightly","schedule":"DAILY 03:00-03:30","matchers":{"host":"*"},"action":"mute"}]`

	fw.replaceErr = errors.New("db down")
	rec := httptest.NewRecorder()
	h.handleMaintenanceWindows(rec, httptest.NewRequest(http.MethodPut, "/maintenance-windows", strings.NewReader(body)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUT with the shared store down = %d, want 503", rec.Code)
	}
	if len(h.currentMaintenanceWindows()) != 0 {
		t.Fatal("a PUT that didn't reach the other replicas was applied here")
	}

	fw.replaceErr = nil
	rec = httptest.NewRecorder()
	h.handleMaintenanceWindows(rec, httptest.NewRequest(http.MethodPut, "/maintenance-windows", strings.NewReader(body)))
	if rec.Code != http.StatusOK || len(h.currentMaintenanceWindows()) != 1 || h.ha.windowsVersion != 2 {
		t.Fatalf("PUT = %d, windows=%d, version=%d", rec.Code, len(h.currentMaintenanceWindows()), h.ha.windowsVersion)
	}

	// Another replica replaces them: this one picks it up on refresh, and
	// GET refreshes before answering.
	fw.mu.Lock()
	fw.set = hastate.WindowSet{Version: 3}
	fw.mu.Unlock()
	rec = httptest.NewRecorder()
	h.handleMaintenanceWindows(rec, httptest.NewRequest(http.MethodGet, "/maintenance-windows", nil))
	if len(h.currentMaintenanceWindows()) != 0 || !strings.Contains(rec.Body.String(), `"maintenance_windows":null`) {
		t.Fatalf("GET after another replica's PUT: %s", rec.Body.String())
	}

	// A database error keeps the current set.
	fw.mu.Lock()
	fw.err = errors.New("db down")
	fw.mu.Unlock()
	h.haRefreshWindows(context.Background())
	if h.ha.windowsVersion != 3 {
		t.Fatal("refresh error changed the version")
	}
}

func TestHA_ButtonPayloadRoundTrip(t *testing.T) {
	cloud := httptest.NewServer(http.NotFoundHandler())
	defer cloud.Close()
	step := escalationStep{display: "anthropic", llm: anthropicAt(cloud.URL)}
	h := &handler{legacyEscalations: []escalationStep{step}}
	codec := h.actionPayloadCodec()
	in := &actionPayload{
		alertName: "cpu_high", host: "h1", labels: map[string]string{"alertname": "cpu_high", "host": "h1"},
		esc: &escalationInput{
			alert:      aiops.Alert{Labels: map[string]string{"alertname": "cpu_high"}, Fingerprint: "fp"},
			logs:       []aiops.LogEntry{{Timestamp: time.Unix(1700000000, 0).UTC(), Line: "日誌 line"}},
			ragContext: "past incident",
		},
	}
	data, err := codec.Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := codec.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	p := got.(*actionPayload)
	if p.alertName != "cpu_high" || p.host != "h1" || p.labels["host"] != "h1" || p.esc == nil {
		t.Fatalf("decoded %+v", p)
	}
	if p.esc.alert.Fingerprint != "fp" || len(p.esc.logs) != 1 || p.esc.logs[0].Line != "日誌 line" ||
		!p.esc.logs[0].Timestamp.Equal(in.esc.logs[0].Timestamp) || p.esc.ragContext != "past incident" {
		t.Fatalf("escalation input = %+v", p.esc)
	}
	if len(p.esc.steps) != 1 || p.esc.steps[0].display != "anthropic" {
		t.Fatalf("escalation chain not rebuilt from the route: %+v", p.esc.steps)
	}
	if _, err := codec.Encode("not a payload"); err == nil {
		t.Fatal("encoding a foreign payload type succeeded")
	}
	noEsc, _ := codec.Encode(&actionPayload{alertName: "a"})
	if p, _ := codec.Decode(noEsc); p.(*actionPayload).esc != nil {
		t.Fatal("payload without escalation decoded with one")
	}
}

func TestHA_MetricsOnlyWhenEnabled(t *testing.T) {
	m := &metrics.Counters{}
	if strings.Contains(scrape(t, m), "victoria_gateway_ha_") {
		t.Fatal("ha series rendered without ha.enabled")
	}
	m.SetHAEnabled()
	m.SetHALeader(true)
	out := scrape(t, m)
	for _, want := range []string{"victoria_gateway_ha_leader 1", "victoria_gateway_ha_leader_changes_total 1", "victoria_gateway_ha_state_fallback_total 0"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	m.SetHALeader(false)
	if out := scrape(t, m); !strings.Contains(out, "victoria_gateway_ha_leader 0") || !strings.Contains(out, "victoria_gateway_ha_leader_changes_total 2") {
		t.Errorf("after losing leadership:\n%s", out)
	}
}
