package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/outbox"
)

// newBlockingLLM answers only after release is closed, so a test can look
// at the outbox while an analysis is still running.
func newBlockingLLM(t *testing.T, reply string, started chan<- struct{}, release <-chan struct{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": reply}}},
		})
	}))
}

func outboxTestAlert(fp string) aiops.Alert {
	return aiops.Alert{
		Status:      "firing",
		Labels:      map[string]string{"alertname": "cpu_high", "host": "test-host"},
		Annotations: map[string]string{"summary": "CPU usage above threshold"},
		StartsAt:    time.Now().Add(-2 * time.Minute).Format(time.RFC3339),
		EndsAt:      "0001-01-01T00:00:00Z",
		Fingerprint: fp,
	}
}

func pendingCount(t *testing.T, s outbox.Store) int {
	t.Helper()
	items, err := s.Pending(context.Background())
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	return len(items)
}

// The row must exist while the analysis runs (that's what a restart
// would find) and be gone once it finishes.
func TestOutbox_RowLivesExactlyAsLongAsTheAnalysis(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	llmSrv := newBlockingLLM(t, "outbox 分析結果", started, release)
	defer llmSrv.Close()

	h := newTestHandler(t, lokiSrv.URL, llmSrv.URL)
	h.async = true
	store := &outbox.MemStore{}
	h.outbox = store
	ch := &captureChannel{name: "cap"}
	h.notifier = newCaptureRouter(t, ch)

	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(string(validAlertmanagerPayload(t))))
	rec := httptest.NewRecorder()
	h.handleAlertmanagerWebhook(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("analysis never reached the LLM")
	}
	items, _ := store.Pending(context.Background())
	if len(items) != 1 {
		t.Fatalf("while running: %d outbox rows, want 1", len(items))
	}
	var stored aiops.Alert
	if err := json.Unmarshal(items[0].Alert, &stored); err != nil || stored.Labels["alertname"] != "cpu_high" {
		t.Fatalf("stored alert = %s (%v)", items[0].Alert, err)
	}

	close(release)
	h.inFlight.Wait()
	if n := pendingCount(t, store); n != 0 {
		t.Errorf("after the analysis: %d outbox rows, want 0", n)
	}
	if len(ch.messages()) != 1 {
		t.Errorf("notifications = %d, want 1", len(ch.messages()))
	}
}

// A failed outbox write costs restart protection, never the analysis.
func TestOutbox_WriteFailureStillAnalyzes(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	llmSrv := newFakeLLM(t, "結果")
	defer llmSrv.Close()

	h := newTestHandler(t, lokiSrv.URL, llmSrv.URL)
	h.async = true
	h.outbox = &outbox.MemStore{FailAdd: true}
	ch := &captureChannel{name: "cap"}
	h.notifier = newCaptureRouter(t, ch)

	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(string(validAlertmanagerPayload(t))))
	h.handleAlertmanagerWebhook(httptest.NewRecorder(), req)
	h.inFlight.Wait()
	if len(ch.messages()) != 1 {
		t.Errorf("notifications = %d, want 1", len(ch.messages()))
	}
}

// What a restart left behind is analyzed again, removed when done, and
// its fingerprint is claimed so Alertmanager's own redelivery is deduped.
func TestOutbox_ReplayRunsLeftoversOnce(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	llmSrv := newFakeLLM(t, "重跑結果")
	defer llmSrv.Close()

	h := newTestHandler(t, lokiSrv.URL, llmSrv.URL)
	h.async = true
	store := &outbox.MemStore{}
	body, _ := json.Marshal(outboxTestAlert("fp-left-behind"))
	if _, err := store.Add(context.Background(), "fp-left-behind", body); err != nil {
		t.Fatal(err)
	}
	h.outbox = store
	ch := &captureChannel{name: "cap"}
	h.notifier = newCaptureRouter(t, ch)

	h.replayOutbox(context.Background())
	h.inFlight.Wait()

	if len(ch.messages()) != 1 {
		t.Fatalf("notifications = %d, want 1", len(ch.messages()))
	}
	if n := pendingCount(t, store); n != 0 {
		t.Errorf("outbox rows after replay = %d, want 0", n)
	}
	if h.claimFingerprint("fp-left-behind") {
		t.Error("replay did not claim the fingerprint; a redelivery would be analyzed a second time")
	}
}

// Too old, re-run too often, or unreadable: dropped without analysis.
func TestOutbox_ReplayGivesUp(t *testing.T) {
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	llmSrv := newFakeLLM(t, "不該出現")
	defer llmSrv.Close()

	h := newTestHandler(t, lokiSrv.URL, llmSrv.URL)
	h.async = true
	ctx := context.Background()
	store := &outbox.MemStore{}

	good, _ := json.Marshal(outboxTestAlert("fp"))
	store.Now = func() time.Time { return time.Now().Add(-outboxMaxAge - time.Minute) }
	_, _ = store.Add(ctx, "stale", good)
	store.Now = nil
	tired, _ := store.Add(ctx, "tired", good)
	for i := 0; i < outboxMaxAttempts; i++ {
		_ = store.Bump(ctx, tired)
	}
	_, _ = store.Add(ctx, "corrupt", []byte("{not json"))

	h.outbox = store
	ch := &captureChannel{name: "cap"}
	h.notifier = newCaptureRouter(t, ch)

	h.replayOutbox(ctx)
	h.inFlight.Wait()

	if len(ch.messages()) != 0 {
		t.Errorf("notifications = %d, want 0", len(ch.messages()))
	}
	if n := pendingCount(t, store); n != 0 {
		t.Errorf("outbox rows = %d, want 0 (all three dropped)", n)
	}
}

// A replayed analysis that is itself cut short counts an attempt, so it
// is eventually given up on instead of replayed forever.
func TestOutbox_ReplayCountsAttempts(t *testing.T) {
	ctx := context.Background()
	store := &outbox.MemStore{}
	body, _ := json.Marshal(outboxTestAlert("fp"))
	id, _ := store.Add(ctx, "fp", body)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	lokiSrv := newFakeLoki(t)
	defer lokiSrv.Close()
	llmSrv := newBlockingLLM(t, "x", started, release)
	defer llmSrv.Close()
	h := newTestHandler(t, lokiSrv.URL, llmSrv.URL)
	h.async = true
	h.outbox = store
	h.notifier = newCaptureRouter(t, &captureChannel{name: "cap"})

	h.replayOutbox(ctx)
	<-started
	items, _ := store.Pending(ctx)
	if len(items) != 1 || items[0].ID != id || items[0].Attempts != 1 {
		t.Fatalf("while re-running: %+v, want id %d with 1 attempt", items, id)
	}
	close(release)
	h.inFlight.Wait()
}
