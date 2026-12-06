// rag-eval measures how well RAG retrieval finds past incidents of the
// same kind, so a change of embedding model, top_k or
// similarity_threshold can be judged by a number instead of by feel.
// Read-only: it never writes to the RAG store, and calls only the
// embedding endpoint.
//
// Usage:
//
//	go run ./cmd/rag-eval \
//	  --postgres-dsn "postgres://user:pass@host:5432/dbname" \
//	  --embedding-endpoint http://llm-host:1234 --embedding-model bge-m3 \
//	  --top-k 3 --threshold 0.75 --min-recall 0.8
//
// Exit codes: 0 report printed (and recall met --min-recall, if set);
// 1 recall below --min-recall; 2 stored vectors come from a different
// embedding model than --embedding-model, so nothing was measured;
// 3 any other error.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

func main() {
	dsn := flag.String("postgres-dsn", os.Getenv("VICTORIA_GATEWAY_RAG_DSN"), "RAG store DSN (or set VICTORIA_GATEWAY_RAG_DSN)")
	endpoint := flag.String("embedding-endpoint", "", "OpenAI-compatible endpoint, same as rag.embedding_endpoint")
	model := flag.String("embedding-model", "", "same as rag.embedding_model; stored rows must have been embedded with it")
	apiKey := flag.String("embedding-api-key", os.Getenv("VICTORIA_GATEWAY_RAG_EMBEDDING_API_KEY"), "only if the endpoint needs one")
	topK := flag.Int("top-k", 3, "same as rag.top_k")
	threshold := flag.Float64("threshold", 0.75, "same as rag.similarity_threshold")
	limit := flag.Int("limit", 0, "use at most this many of the most recent confirmed records as queries (0 = all)")
	minRecall := flag.Float64("min-recall", 0, "exit 1 when recall@K is below this (0 = only report)")
	asJSON := flag.Bool("json", false, "print the report as JSON")
	flag.Parse()

	if *dsn == "" || *endpoint == "" || *model == "" {
		fmt.Fprintln(os.Stderr, "❌ --postgres-dsn, --embedding-endpoint and --embedding-model are required")
		os.Exit(3)
	}
	store, err := rag.OpenPostgres(*dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ connect to RAG store: %v\n", err)
		os.Exit(3)
	}
	defer func() { _ = store.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	opt := evalOptions{model: *model, topK: *topK, threshold: *threshold, limit: *limit}
	rep, err := runEval(ctx, store, rag.NewEmbedder(*endpoint, *model, *apiKey), opt)
	os.Exit(report(os.Stdout, os.Stderr, rep, err, opt, *minRecall, *asJSON))
}

// report prints rep (or err) and returns the exit code.
func report(out, errOut io.Writer, rep evalReport, err error, opt evalOptions, minRecall float64, asJSON bool) int {
	pf := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	var mm errModelMismatch
	if errors.As(err, &mm) {
		_, _ = fmt.Fprintf(errOut, "❌ %v\n", err)
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "❌ %v\n", err)
		return 3
	}
	code := 0
	if minRecall > 0 && rep.Evaluated > 0 && rep.Recall() < minRecall {
		code = 1
	}
	if asJSON {
		_ = json.NewEncoder(out).Encode(struct {
			evalReport
			TopK        int     `json:"top_k"`
			Threshold   float64 `json:"threshold"`
			Recall      float64 `json:"recall_at_k"`
			RecallShown float64 `json:"recall_at_k_above_threshold"`
		}{rep, opt.topK, opt.threshold, rep.Recall(), rep.RecallShown()})
		return code
	}
	pf("RAG retrieval eval (model %s, top_k %d, threshold %.2f)\n", opt.model, opt.topK, opt.threshold)
	pf("  confirmed records:  %d (used as queries: %d)\n", rep.Corpus, rep.Queries)
	pf("  no other record with the same alert name, not counted: %d\n", rep.NoRelated)
	if rep.UnknownModelRows {
		pf("  ⚠️  some rows predate the embedding_model column; if they came from another model, their scores are noise\n")
	}
	if rep.Evaluated == 0 {
		pf("  nothing to evaluate: no alert name has two or more confirmed records yet\n")
		return 0
	}
	pf("  recall@%d:                          %.1f%% (%d/%d)\n", opt.topK, 100*rep.Recall(), rep.Hits, rep.Evaluated)
	pf("  recall@%d at or above the threshold: %.1f%% (%d/%d), what a notification would show\n", opt.topK, 100*rep.RecallShown(), rep.HitsShown, rep.Evaluated)
	pf("  mean best similarity: same alert %.3f, other alerts %.3f (gap %.3f)\n", rep.MeanSameSim, rep.MeanOtherSim, rep.MeanSameSim-rep.MeanOtherSim)
	if len(rep.Misses) > 0 {
		pf("  misses:\n")
		for _, m := range rep.Misses {
			pf("    #%d %s on %s → got %s\n", m.ID, m.AlertName, m.Host, strings.Join(m.Got, ", "))
		}
	}
	if code == 1 {
		pf("❌ recall@%d %.1f%% is below --min-recall %.1f%%\n", opt.topK, 100*rep.Recall(), 100*minRecall)
	}
	return code
}
