package main

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sort"
	"strings"
	"testing"

	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

// fakeStore searches by cosine similarity over in-memory vectors, so the
// eval logic runs against a real ranking without Postgres.
type fakeStore struct {
	models  []string
	records []rag.Record
	vecs    map[int64][]float32
}

func (f *fakeStore) DistinctEmbeddingModels(context.Context) ([]string, error) { return f.models, nil }
func (f *fakeStore) AllConfirmed(context.Context) ([]rag.Record, error)        { return f.records, nil }
func (f *fakeStore) Search(_ context.Context, q []float32, k int) ([]rag.Record, error) {
	out := make([]rag.Record, 0, len(f.records))
	for _, r := range f.records {
		r.Similarity = cosine(q, f.vecs[r.ID])
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Similarity > out[j].Similarity })
	if len(out) > k {
		out = out[:k]
	}
	return out, nil
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i] * b[i])
		na += float64(a[i] * a[i])
		nb += float64(b[i] * b[i])
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// fakeEmbedder maps query text to the vector of the record it was built
// from: the eval queries with exactly what was captured.
type fakeEmbedder struct{ byText map[string][]float32 }

func (f fakeEmbedder) Embed(text string) ([]float32, error) {
	if v, ok := f.byText[text]; ok {
		return v, nil
	}
	return nil, errors.New("unexpected text " + text)
}

func build(models []string, recs []rag.Record, vecs map[int64][]float32) (*fakeStore, fakeEmbedder) {
	emb := fakeEmbedder{byText: map[string][]float32{}}
	for _, r := range recs {
		emb.byText[rag.BuildQueryText(r.AlertName, r.Host, r.Summary, []string{r.LogExcerpt})] = vecs[r.ID]
	}
	return &fakeStore{models: models, records: recs, vecs: vecs}, emb
}

func TestRunEval_RecallAndMisses(t *testing.T) {
	recs := []rag.Record{
		{ID: 1, AlertName: "DiskFull", Host: "a", Summary: "disk a"},
		{ID: 2, AlertName: "diskfull", Host: "b", Summary: "disk b"}, // case-insensitive relative of 1
		{ID: 3, AlertName: "HighCPU", Host: "a", Summary: "cpu a"},
		{ID: 4, AlertName: "HighCPU", Host: "c", Summary: "cpu c, but embedded like a disk alert"},
		{ID: 5, AlertName: "Lonely", Host: "z", Summary: "only one"},
	}
	vecs := map[int64][]float32{
		1: {1, 0, 0}, 2: {0.9, 0.1, 0},
		3: {0, 1, 0}, 4: {0.95, 0.05, 0}, // 4 lands among the disk alerts: a miss with top_k 1
		5: {0, 0, 1},
	}
	store, emb := build([]string{"m"}, recs, vecs)
	rep, err := runEval(context.Background(), store, emb, evalOptions{model: "m", topK: 1, threshold: 0.99})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Corpus != 5 || rep.Queries != 5 || rep.NoRelated != 1 || rep.Evaluated != 4 {
		t.Fatalf("counts = %+v", rep)
	}
	// top_k 1: the mis-embedded 4 sits closer to 1 and 2 (cosine ~0.999
	// and ~0.998) than they sit to each other (~0.994), and 3's nearest
	// other is 2. Every evaluated record misses: exactly the kind of
	// failure this tool is for.
	if rep.Hits != 0 || len(rep.Misses) != 4 {
		t.Errorf("top_k 1: hits %d misses %+v, want 0 and 4", rep.Hits, rep.Misses)
	}
	if rep.Hits+len(rep.Misses) != rep.Evaluated {
		t.Errorf("hits %d + misses %d != evaluated %d", rep.Hits, len(rep.Misses), rep.Evaluated)
	}
	for _, m := range rep.Misses {
		if m.ID == 5 {
			t.Error("a record with no relative was counted as a miss")
		}
		if len(m.Got) != 1 {
			t.Errorf("miss %d got %v, want exactly top_k results", m.ID, m.Got)
		}
	}

	// With top_k 3 every evaluated record finds its relative.
	rep, err = runEval(context.Background(), store, emb, evalOptions{model: "m", topK: 3, threshold: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Hits != 4 || rep.Recall() != 1 {
		t.Errorf("top_k 3: hits %d recall %.2f, want 4 and 1.0 (misses %+v)", rep.Hits, rep.Recall(), rep.Misses)
	}
	// The HighCPU pair (3, 4) only have each other, at cosine ~0.05:
	// retrieved within top 3, but below 0.5, so a notification shows
	// neither. Only the DiskFull pair counts.
	if rep.HitsShown != 2 {
		t.Errorf("hits shown = %d, want 2", rep.HitsShown)
	}
	if rep.MeanSameSim <= 0 {
		t.Errorf("mean same-alert similarity = %v", rep.MeanSameSim)
	}
}

// The record must never count as its own relative.
func TestRunEval_SelfIsExcluded(t *testing.T) {
	recs := []rag.Record{
		{ID: 1, AlertName: "A", Host: "h", Summary: "x"},
		{ID: 2, AlertName: "A", Host: "h", Summary: "y"},
		{ID: 3, AlertName: "B", Host: "h", Summary: "z"},
	}
	vecs := map[int64][]float32{1: {1, 0}, 2: {0, 1}, 3: {1, 0.01}}
	store, emb := build([]string{"m"}, recs, vecs)
	rep, err := runEval(context.Background(), store, emb, evalOptions{model: "m", topK: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 1's nearest other is 3 (B): a miss. Counting itself would have hidden it.
	if rep.Hits != 0 || len(rep.Misses) != 2 {
		t.Errorf("hits %d misses %+v, want 0 hits and both A records missed", rep.Hits, rep.Misses)
	}
}

func TestRunEval_ModelChecks(t *testing.T) {
	recs := []rag.Record{{ID: 1, AlertName: "A"}, {ID: 2, AlertName: "A"}}
	vecs := map[int64][]float32{1: {1}, 2: {1}}

	store, emb := build([]string{"m", "old-model"}, recs, vecs)
	_, err := runEval(context.Background(), store, emb, evalOptions{model: "m", topK: 1})
	var mm errModelMismatch
	if !errors.As(err, &mm) || !strings.Contains(err.Error(), "old-model") {
		t.Fatalf("err = %v, want a model mismatch naming old-model", err)
	}
	var out, errOut bytes.Buffer
	if code := report(&out, &errOut, evalReport{}, err, evalOptions{}, 0, false); code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}

	// Rows from before the column: measured, with a note.
	store, emb = build([]string{"m", ""}, recs, vecs)
	rep, err := runEval(context.Background(), store, emb, evalOptions{model: "m", topK: 1})
	if err != nil || !rep.UnknownModelRows || rep.Hits != 2 {
		t.Errorf("rep %+v err %v, want measured with UnknownModelRows", rep, err)
	}
}

func TestReport_MinRecallAndEmpty(t *testing.T) {
	var out, errOut bytes.Buffer
	low := evalReport{Evaluated: 10, Hits: 5}
	if code := report(&out, &errOut, low, nil, evalOptions{topK: 3}, 0.8, false); code != 1 {
		t.Errorf("recall 0.5 under min 0.8: exit %d, want 1", code)
	}
	if !strings.Contains(out.String(), "below --min-recall") {
		t.Errorf("output does not say why: %s", out.String())
	}
	out.Reset()
	if code := report(&out, &errOut, low, nil, evalOptions{topK: 3}, 0, false); code != 0 {
		t.Errorf("no --min-recall: exit %d, want 0", code)
	}
	out.Reset()
	if code := report(&out, &errOut, evalReport{Corpus: 1, Queries: 1, NoRelated: 1}, nil, evalOptions{topK: 3}, 0.8, false); code != 0 || !strings.Contains(out.String(), "nothing to evaluate") {
		t.Errorf("empty corpus: exit %d output %q", code, out.String())
	}
	out.Reset()
	if code := report(&out, &errOut, low, nil, evalOptions{topK: 3}, 0, true); code != 0 || !strings.Contains(out.String(), `"recall_at_k":0.5`) {
		t.Errorf("json: exit %d output %s", code, out.String())
	}
}
