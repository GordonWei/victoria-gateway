package main

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"unicode/utf8"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

func TestHandleJudgment_ConfirmedRecordGoesToIncidents(t *testing.T) {
	store := &fakeRAGStore{pending: []rag.Record{{ID: 5}}}
	h := &handler{judgments: newFakeJudgments(), rag: store}
	for id, want := range map[string]string{"5": "/pending/5", "6": "/incidents/6"} {
		w := postVerdict(h, "/judgment/"+id, url.Values{"verdict": {"correct"}, "back": {"pending"}})
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
			t.Errorf("id %s: %d %q, want %q", id, w.Code, w.Header().Get("Location"), want)
		}
	}
}

func TestEscalateButtonIsRecorded(t *testing.T) {
	r := newTGRig(t, 5)
	cloud := countingCloud(t, "cloud root cause analysis", http.StatusOK, r.cloudCalls)
	defer cloud.Close()
	f := newFakeJudgments()
	r.h.judgments = f
	res := r.localResult(t, cloud.URL)
	p := &actionPayload{alertName: res.AlertName, host: res.Host, labels: tgLabels, esc: res.escInput, incidentID: 7}
	r.h.execTelegramAction(context.Background(), tgactions.KindEscalate, p, tgactions.User{ID: tgTestUser})
	r.h.inFlight.Wait()
	if len(f.pressed) != 1 || f.pressed[0] != 7 {
		t.Fatalf("recorded = %v, want [7]", f.pressed)
	}
}

func TestStoredEscalateButtonKeepsAllowedSources(t *testing.T) {
	h := &handler{legacyEscalations: []escalationStep{
		{display: "any"},
		{display: "grafana-only", allowedSources: []string{"grafana"}},
	}}
	codec := h.actionPayloadCodec()
	data, err := codec.Encode(&actionPayload{esc: &escalationInput{alert: aiops.Alert{Source: "alertmanager"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := codec.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if steps := got.(*actionPayload).esc.steps; len(steps) != 1 || steps[0].display != "any" {
		t.Fatalf("steps = %s", stepDisplays(steps))
	}
}

func TestTailExcerpt(t *testing.T) {
	for _, in := range []string{"前面中文log", "bad \xff byte", "nul \x00 byte"} {
		for max := 1; max <= len(in); max++ {
			got := tailExcerpt(in, max)
			if !utf8.ValidString(got) || len(got) > max {
				t.Fatalf("tailExcerpt(%q, %d) = %q", in, max, got)
			}
		}
	}
}
