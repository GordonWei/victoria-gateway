package main

import (
	"context"
	"fmt"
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

func TestErrorLineMatches(t *testing.T) {
	yes := []string{
		`2026/12/08 01:04:01 ...ls/repo.go:42:GetRepo() [E] dial tcp 192.0.2.50:5432: connect: connection refused`,
		`level=error msg="boom"`,
		`ERROR something broke`,
		`panic: runtime error: index out of range`,
		`Traceback (most recent call last):`,
		`[I] router: completed POST /api/actions/runner.v1.RunnerService/FetchTask 500 Internal Server Error in 3.1ms`,
		`request failed: timeout`,
	}
	no := []string{
		`[I] router: completed GET /info/refs 200 OK in 5.2ms`,
		`level=info msg="started"`,
		`terrors and errands`, // word boundary: not "error"
	}
	for _, l := range yes {
		if !errorLine.MatchString(l) {
			t.Errorf("should match: %s", l)
		}
	}
	for _, l := range no {
		if errorLine.MatchString(l) {
			t.Errorf("should not match: %s", l)
		}
	}
}

func entries(base time.Time, lines ...string) []aiops.LogEntry {
	out := make([]aiops.LogEntry, len(lines))
	for i, l := range lines {
		out[i] = aiops.LogEntry{Timestamp: base.Add(time.Duration(i) * time.Second), Line: l}
	}
	return out
}

func TestKeepErrorsFirst_UnderLimitUnchanged(t *testing.T) {
	logs := entries(time.Unix(0, 0), "a", "[E] b", "c")
	got, errs := keepErrorsFirst(logs, 10)
	if len(got) != 3 || errs != 1 {
		t.Fatalf("got %d entries, %d errors; want 3, 1", len(got), errs)
	}
}

// The 2026-12-08 shape: an old burst of errors followed by many newer info
// lines. Plain "newest limit lines" would keep only info lines.
func TestKeepErrorsFirst_OldErrorsSurviveNewInfo(t *testing.T) {
	var lines []string
	for i := 0; i < 5; i++ {
		lines = append(lines, fmt.Sprintf("[E] dial tcp db:5432: connection refused #%d", i))
	}
	for i := 0; i < 50; i++ {
		lines = append(lines, fmt.Sprintf("[I] GET /info/refs 200 OK #%d", i))
	}
	got, errs := keepErrorsFirst(entries(time.Unix(0, 0), lines...), 10)
	if errs != 5 {
		t.Errorf("errors counted = %d, want 5", errs)
	}
	if len(got) != 10 {
		t.Fatalf("kept %d, want 10", len(got))
	}
	nErr := 0
	for _, e := range got {
		if errorLine.MatchString(e.Line) {
			nErr++
		}
	}
	if nErr != 5 {
		t.Errorf("kept %d error lines, want all 5", nErr)
	}
	// The 5 info lines kept are the newest ones, and order is preserved.
	if got[len(got)-1].Line != "[I] GET /info/refs 200 OK #49" {
		t.Errorf("last kept = %q, want the newest info line", got[len(got)-1].Line)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Timestamp.Before(got[i-1].Timestamp) {
			t.Fatalf("order not preserved at %d", i)
		}
	}
}

func TestKeepErrorsFirst_TooManyErrorsKeepsNewestErrors(t *testing.T) {
	var lines []string
	for i := 0; i < 20; i++ {
		lines = append(lines, fmt.Sprintf("[E] err #%d", i))
	}
	// Newest-first, as Loki's default direction returns them.
	logs := entries(time.Unix(0, 0), lines...)
	for i, j := 0, len(logs)-1; i < j; i, j = i+1, j-1 {
		logs[i], logs[j] = logs[j], logs[i]
	}
	got, _ := keepErrorsFirst(logs, 3)
	want := []string{"[E] err #19", "[E] err #18", "[E] err #17"}
	if len(got) != 3 {
		t.Fatalf("kept %d, want 3", len(got))
	}
	for i := range want {
		if got[i].Line != want[i] {
			t.Errorf("kept[%d] = %q, want %q (newest errors, backend order)", i, got[i].Line, want[i])
		}
	}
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
