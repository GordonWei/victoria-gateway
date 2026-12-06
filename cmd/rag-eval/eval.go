package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

// evalStore is the slice of the RAG store rag-eval reads. Read-only.
type evalStore interface {
	DistinctEmbeddingModels(ctx context.Context) ([]string, error)
	AllConfirmed(ctx context.Context) ([]rag.Record, error)
	Search(ctx context.Context, embedding []float32, topK int) ([]rag.Record, error)
}

// embedder is rag.Embedder's Embed, so tests can use a fake.
type embedder interface {
	Embed(text string) ([]float32, error)
}

// errModelMismatch means stored vectors came from a different embedding
// model than the one being evaluated: similarities between them are
// meaningless, so no recall number is produced at all.
type errModelMismatch struct {
	configured string
	stored     []string
}

func (e errModelMismatch) Error() string {
	return fmt.Sprintf("stored rows were embedded with %s but --embedding-model is %q; scores across models mean nothing, so no recall is reported (re-embed the rows, or evaluate with the model they were made with)",
		strings.Join(e.stored, ", "), e.configured)
}

type evalOptions struct {
	model     string  // the embedding model the vectors must come from
	topK      int     // rag.top_k
	threshold float64 // rag.similarity_threshold: what notifications show
	limit     int     // max records used as queries (0 = all)
}

// miss is one query whose same-alert relatives were not retrieved.
type miss struct {
	ID        int64  `json:"id"`
	AlertName string `json:"alert_name"`
	Host      string `json:"host"`
	// Got is what came back instead, as "alertname (similarity)".
	Got []string `json:"got"`
}

type evalReport struct {
	Corpus    int `json:"corpus"`     // confirmed records
	Queries   int `json:"queries"`    // records used as a query
	NoRelated int `json:"no_related"` // queries whose alert name occurs nowhere else: nothing to find, not counted
	Evaluated int `json:"evaluated"`  // Queries - NoRelated: the recall denominator
	Hits      int `json:"hits"`       // a same-alert record was in the top K
	HitsShown int `json:"hits_shown"` // ...and at or above the threshold, so a notification would show it
	// MeanSameSim / MeanOtherSim average the best same-alert and best
	// other-alert similarity per evaluated query: the gap between them is
	// how well the embedding separates "the same kind of incident" from
	// "something else".
	MeanSameSim  float64 `json:"mean_same_similarity"`
	MeanOtherSim float64 `json:"mean_other_similarity"`
	Misses       []miss  `json:"misses"`
	// UnknownModelRows: some rows predate the embedding_model column, so
	// whether they match the model can't be checked.
	UnknownModelRows bool `json:"unknown_model_rows"`
}

func (r evalReport) Recall() float64      { return ratio(r.Hits, r.Evaluated) }
func (r evalReport) RecallShown() float64 { return ratio(r.HitsShown, r.Evaluated) }

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

// runEval is leave-one-out over the confirmed records: each one is
// embedded the way it was captured (rag.BuildQueryText of alert name,
// host, summary and log excerpt), searched for, and counts as a hit when
// another record with the same alert name comes back in the top K. The
// record itself is dropped from its own results.
//
// It approximates a live query rather than replaying one: a live alert
// is searched with its description annotation, which isn't stored, so
// here the stored summary stands in for it.
func runEval(ctx context.Context, store evalStore, emb embedder, opt evalOptions) (evalReport, error) {
	var rep evalReport
	models, err := store.DistinctEmbeddingModels(ctx)
	if err != nil {
		return rep, err
	}
	// A known, different model is fatal. Rows from before the
	// embedding_model column existed ("") can't be told apart, so they
	// only get a note: refusing on them would make the tool useless on
	// any older deployment.
	var other []string
	for _, m := range models {
		switch m {
		case opt.model:
		case "":
			rep.UnknownModelRows = true
		default:
			other = append(other, m)
		}
	}
	if len(other) > 0 {
		return rep, errModelMismatch{configured: opt.model, stored: other}
	}
	all, err := store.AllConfirmed(ctx)
	if err != nil {
		return rep, err
	}
	rep.Corpus = len(all)

	count := map[string]int{}
	for _, r := range all {
		count[strings.ToLower(r.AlertName)]++
	}
	queries := all
	if opt.limit > 0 && len(queries) > opt.limit {
		queries = queries[len(queries)-opt.limit:] // most recent
	}
	rep.Queries = len(queries)

	var sameSum, otherSum float64
	for _, q := range queries {
		name := strings.ToLower(q.AlertName)
		if count[name] < 2 {
			rep.NoRelated++
			continue
		}
		vec, err := emb.Embed(rag.BuildQueryText(q.AlertName, q.Host, q.Summary, []string{q.LogExcerpt}))
		if err != nil {
			return rep, fmt.Errorf("embed record %d: %w", q.ID, err)
		}
		// One extra, since the record itself is usually the top match.
		got, err := store.Search(ctx, vec, opt.topK+1)
		if err != nil {
			return rep, fmt.Errorf("search for record %d: %w", q.ID, err)
		}
		var results []rag.Record
		for _, g := range got {
			if g.ID != q.ID {
				results = append(results, g)
			}
		}
		if len(results) > opt.topK {
			results = results[:opt.topK]
		}

		rep.Evaluated++
		hit, shown := false, false
		bestSame, bestOther := 0.0, 0.0
		var gotNames []string
		for _, g := range results {
			gotNames = append(gotNames, fmt.Sprintf("%s (%.2f)", g.AlertName, g.Similarity))
			if strings.ToLower(g.AlertName) == name {
				hit = true
				if g.Similarity >= opt.threshold {
					shown = true
				}
				if g.Similarity > bestSame {
					bestSame = g.Similarity
				}
			} else if g.Similarity > bestOther {
				bestOther = g.Similarity
			}
		}
		sameSum += bestSame
		otherSum += bestOther
		if hit {
			rep.Hits++
		} else {
			rep.Misses = append(rep.Misses, miss{ID: q.ID, AlertName: q.AlertName, Host: q.Host, Got: gotNames})
		}
		if shown {
			rep.HitsShown++
		}
	}
	if rep.Evaluated > 0 {
		rep.MeanSameSim = sameSum / float64(rep.Evaluated)
		rep.MeanOtherSim = otherSum / float64(rep.Evaluated)
	}
	sort.SliceStable(rep.Misses, func(i, j int) bool { return rep.Misses[i].AlertName < rep.Misses[j].AlertName })
	return rep, nil
}
