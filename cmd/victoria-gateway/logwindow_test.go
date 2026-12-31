package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
)

func TestAlertLookback(t *testing.T) {
	def := 5 * time.Minute
	cases := []struct {
		ann  string
		want time.Duration
	}{
		{"", def},
		{"15m", 15 * time.Minute},
		{" 20m ", 20 * time.Minute},
		{"10s", time.Minute},     // below the floor
		{"72h", 24 * time.Hour},  // above the ceiling
		{"fifteen minutes", def}, // not a duration
		{"-5m", def},             // negative
		{"0s", def},              // zero
	}
	for _, c := range cases {
		a := aiops.Alert{Annotations: map[string]string{}}
		if c.ann != "" {
			a.Annotations[lookbackAnnotation] = c.ann
		}
		if got := alertLookback(a, def); got != c.want {
			t.Errorf("vg_lookback %q: got %s, want %s", c.ann, got, c.want)
		}
	}
	if got := alertLookback(aiops.Alert{}, def); got != def {
		t.Errorf("nil annotations: got %s, want %s", got, def)
	}
}

func entries(base time.Time, lines ...string) []aiops.LogEntry {
	out := make([]aiops.LogEntry, len(lines))
	for i, l := range lines {
		out[i] = aiops.LogEntry{Timestamp: base.Add(time.Duration(i) * time.Second), Line: l}
	}
	return out
}

type limitRecordingLogSource struct {
	gotLimit int
	logs     []aiops.LogEntry
}

func (r *limitRecordingLogSource) QueryRange(_ context.Context, _ aiops.LogIdentity, _, _ time.Time, limit int) ([]aiops.LogEntry, error) {
	r.gotLimit = limit
	return r.logs, nil
}

func TestQueryLogsErrorsFirst_FetchesMoreThenTrims(t *testing.T) {
	src := &limitRecordingLogSource{logs: entries(time.Unix(0, 0), "[E] x", "a", "b", "c", "d")}
	got, errs, err := queryLogsErrorsFirst(context.Background(), src, aiops.LogIdentity{Host: "h"}, time.Unix(0, 0), time.Unix(60, 0), 2)
	if err != nil {
		t.Fatal(err)
	}
	if src.gotLimit != 2*errorFetchFactor {
		t.Errorf("fetched with limit %d, want %d", src.gotLimit, 2*errorFetchFactor)
	}
	if len(got) != 2 || got[0].Line != "[E] x" || got[1].Line != "d" || errs != 1 {
		t.Errorf("got %+v (errors %d), want [E] x then newest info d", got, errs)
	}

	src = &limitRecordingLogSource{}
	if _, _, err := queryLogsErrorsFirst(context.Background(), src, aiops.LogIdentity{Host: "h"}, time.Time{}, time.Time{}, 4000); err != nil {
		t.Fatal(err)
	}
	if src.gotLimit != maxErrorFetch {
		t.Errorf("large limit fetched %d, want cap %d", src.gotLimit, maxErrorFetch)
	}
}

type windowLogSource struct {
	mu     sync.Mutex
	starts []time.Time
}

func (w *windowLogSource) QueryRange(_ context.Context, _ aiops.LogIdentity, start, _ time.Time, _ int) ([]aiops.LogEntry, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.starts = append(w.starts, start)
	return []aiops.LogEntry{{Timestamp: time.Now(), Line: "[E] dial tcp db:5432: connection refused"}}, nil
}

// End to end through summarizeOne: the vg_lookback annotation moves the
// start of the log query; without it the global lookback applies.
func TestSummarizeOne_VgLookbackAnnotationMovesLogWindow(t *testing.T) {
	llmSrv := newFakeLLM(t, `{"summary": "db refused", "confidence": "high", "escalate": false, "reason": "clear"}`)
	defer llmSrv.Close()
	h := newTestHandler(t, "http://unused-legacy-loki", llmSrv.URL)
	src := &windowLogSource{}
	h.logs = nil
	h.router = &hybridRouter{routes: []hybridRoute{
		{isDefault: true, target: alertRoute{name: "default", logs: src, logSourceName: "onprem"}},
	}}
	startsAt := time.Now().Add(-2 * time.Minute).UTC().Truncate(time.Second)

	for _, tc := range []struct {
		ann  map[string]string
		want time.Duration
	}{
		{map[string]string{lookbackAnnotation: "15m"}, 15 * time.Minute},
		{nil, h.lookback},
	} {
		res := h.summarizeOne(aiops.Alert{
			Status:      "firing",
			Labels:      map[string]string{"alertname": "LogErrorSpikeK8s", "namespace": "gitea", "pod": "gitea-0"},
			Annotations: tc.ann,
			StartsAt:    startsAt.Format(time.RFC3339),
		})
		if res.Error != "" {
			t.Fatalf("summarizeOne error: %s", res.Error)
		}
		src.mu.Lock()
		got := src.starts[len(src.starts)-1]
		src.mu.Unlock()
		if want := startsAt.Add(-tc.want); !got.Equal(want) {
			t.Errorf("annotations %v: log query started at %s, want %s (startsAt − %s)", tc.ann, got, want, tc.want)
		}
	}
}
