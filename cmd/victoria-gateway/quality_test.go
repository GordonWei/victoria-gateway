package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/metrics"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

type fakeJudgments struct {
	verdicts  map[int64]string
	escalated map[int64]bool
	counts    rag.QualityCounts
	pressed   []int64
}

func (f *fakeJudgments) RecordAnalysis(_ context.Context, id int64, escalated bool) error {
	f.escalated[id] = escalated
	return nil
}

func (f *fakeJudgments) RecordButtonEscalation(_ context.Context, id int64) error {
	f.pressed = append(f.pressed, id)
	return nil
}

func (f *fakeJudgments) SetVerdict(_ context.Context, id int64, verdict, _ string) error {
	if id == 404 {
		return rag.ErrNotFound
	}
	f.verdicts[id] = verdict
	return nil
}

func (f *fakeJudgments) GetJudgment(_ context.Context, id int64) (rag.Judgment, error) {
	return rag.Judgment{Verdict: f.verdicts[id], By: "tester"}, nil
}

func (f *fakeJudgments) QualityCounts(context.Context, time.Time) (rag.QualityCounts, error) {
	return f.counts, nil
}

func (f *fakeJudgments) WrongAnalyses(context.Context, time.Time, int) ([]rag.WrongAnalysis, error) {
	return []rag.WrongAnalysis{{ID: 7, AlertName: "InstanceDown", Status: rag.StatusConfirmed}}, nil
}

func newFakeJudgments() *fakeJudgments {
	return &fakeJudgments{verdicts: map[int64]string{}, escalated: map[int64]bool{}}
}

func postVerdict(h *handler, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.handleJudgment(w, req)
	return w
}

func TestHandleJudgment(t *testing.T) {
	f := newFakeJudgments()
	h := &handler{judgments: f}

	w := postVerdict(h, "/judgment/5", url.Values{"verdict": {"wrong"}, "back": {"pending"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/pending/5" || f.verdicts[5] != "wrong" {
		t.Fatalf("got %d %q %q", w.Code, w.Header().Get("Location"), f.verdicts[5])
	}
	// back is a choice of two pages, never a URL to follow.
	w = postVerdict(h, "/judgment/5", url.Values{"verdict": {""}, "back": {"https://example.org/"}})
	if w.Header().Get("Location") != "/pending/5" || f.verdicts[5] != "" {
		t.Fatalf("got %q %q", w.Header().Get("Location"), f.verdicts[5])
	}
	if w = postVerdict(h, "/judgment/5", url.Values{"verdict": {"maybe"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("bad verdict: %d", w.Code)
	}
	if w = postVerdict(h, "/judgment/404", url.Values{"verdict": {"correct"}}); w.Code != http.StatusNotFound {
		t.Fatalf("missing id: %d", w.Code)
	}
}

func TestQualityPage_RatesAndLanguages(t *testing.T) {
	f := newFakeJudgments()
	f.counts = rag.QualityCounts{
		Local:     rag.Tally{Correct: 3, Wrong: 1, Unlabeled: 6},
		Escalated: rag.Tally{Correct: 2},
	}
	for lang, want := range map[string]string{"": "漏升級", "en": "Missed escalations"} {
		h := &handler{judgments: f, cloudOnlyLanguage: lang}
		w := httptest.NewRecorder()
		h.handleQuality(w, httptest.NewRequest(http.MethodGet, "/quality", nil))
		body := w.Body.String()
		for _, s := range []string{want, "75.0%", "1 / 4 · 25.0%", "83.3%", `href="/incidents/7"`} {
			if !strings.Contains(body, s) {
				t.Errorf("lang %q: missing %q", lang, s)
			}
		}
	}
}

func TestQualityPage_NothingJudged_NoDivideByZero(t *testing.T) {
	h := &handler{judgments: newFakeJudgments()}
	w := httptest.NewRecorder()
	h.handleQuality(w, httptest.NewRequest(http.MethodGet, "/quality?days=0", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "0 / 0 · —") {
		t.Fatalf("got %d", w.Code)
	}
}

func TestDetailPages_VerdictButtonsOnlyWhenEnabled(t *testing.T) {
	store := &fakeRAGStore{records: []rag.Record{{ID: 1, AlertName: "InstanceDown", Status: rag.StatusConfirmed, Resolution: "r"}}}
	for _, enabled := range []bool{false, true} {
		h := &handler{rag: store}
		if enabled {
			h.judgments = newFakeJudgments()
		}
		w := httptest.NewRecorder()
		h.handleIncidentDetail(w, httptest.NewRequest(http.MethodGet, "/incidents/1", nil))
		if got := strings.Contains(w.Body.String(), `action="/judgment/1"`); got != enabled || w.Code != http.StatusOK {
			t.Errorf("enabled=%v: code %d, buttons %v", enabled, w.Code, got)
		}
	}
}

func TestMetrics_Judgments(t *testing.T) {
	c := &metrics.Counters{}
	scrape := func() string {
		w := httptest.NewRecorder()
		c.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return w.Body.String()
	}
	if strings.Contains(scrape(), "victoria_gateway_judgments") {
		t.Fatal("family present without a source")
	}
	c.SetJudgmentSource(func() ([]metrics.JudgmentSample, error) {
		return judgmentSamples(rag.QualityCounts{Local: rag.Tally{Wrong: 2}}), nil
	})
	if !strings.Contains(scrape(), `victoria_gateway_judgments{scope="local",verdict="wrong"} 2`) {
		t.Fatal("missing sample")
	}
}
