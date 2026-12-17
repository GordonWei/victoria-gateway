package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/mask"
	"github.com/gordonwei/victoria-gateway/pkg/observe"
)

// triage is the side-effect-free half of the alert pipeline: look up the
// logs, mask them, find similar past incidents, ask the local model, and
// escalate only when the local model itself asks to and the caller
// allowed it. It never claims a fingerprint, stores a pending incident,
// opens an issue or pushes a notification — those belong to the webhook
// path (summarizeOneCtx), which shares queryAlertLogs, maskInputs,
// retrieveRAGContext and the escalation chain with it.
//
// Unlike summarizeOneCtx it ignores escalation.always_cloud and the judge:
// an A2A caller picks the alert name, so either would let a caller buy a
// cloud call by choosing a name.

// triageQuery is one validated question: what to look at and when.
type triageQuery struct {
	alert    aiops.Alert // labels only, already sanitized; Source is set
	identity aiops.LogIdentity
	display  string
	start    time.Time
	end      time.Time
}

// triageOptions are the per-call switches the A2A server decides.
type triageOptions struct {
	allowEscalation bool
	excerptRunes    int // 0: no excerpt
}

// triageResult is what a triage hands back. Every string in it is masked.
type triageResult struct {
	Summary           string
	Confidence        string
	AnalyzedBy        string // "local" or "cloud"
	EscalatedTo       string
	EscalationWanted  bool
	EscalationReason  string
	EscalationSkipped string // why a wanted escalation did not happen
	LogLines          int
	ErrorLines        int
	Excerpt           string
	Similar           []similarRef
}

type similarRef struct {
	Ref  string `json:"ref"`
	Date string `json:"date"`
}

// errTriageLogQuery wraps a failed log query; its text can quote a
// backend URL, so callers outside the process get a generic message.
var errTriageLogQuery = errors.New("log query failed")

func (h *handler) triage(ctx context.Context, q triageQuery, opt triageOptions) (triageResult, error) {
	var res triageResult
	name := q.alert.Labels["alertname"]
	route := h.route(q.alert.Labels)
	if route.logs == nil {
		return res, errors.New("no log source matched this request")
	}
	logs, errLines, err := h.queryAlertLogs(ctx, name, route, q.identity.ForLogQuery(), q.start, q.end)
	if err != nil {
		log.Printf("a2a: triage %q log query: %v", q.display, err)
		return res, errTriageLogQuery
	}
	res.LogLines, res.ErrorLines = len(logs), errLines

	alert, logs := h.maskInputs(q.alert, logs)
	if opt.excerptRunes > 0 {
		res.Excerpt = errorExcerpt(logs, opt.excerptRunes)
	}

	_, rspan := h.tr().Start(ctx, "rag.retrieve")
	ragContext, similar := h.retrieveRAGContext(alert, logs)
	observe.End(rspan, "", attribute.Int("rag.similar", len(similar)))
	ragContext = h.maskText(ragContext)
	for _, s := range similar {
		res.Similar = append(res.Similar, similarRef{Ref: mask.RedactLikelyCredentials(s.Ref), Date: s.Date})
	}

	if h.summarizer == nil {
		return res, errors.New("no local summarizer is configured")
	}
	_, lspan := h.tr().Start(ctx, "llm.local")
	local, err := h.summarizer.Summarize(alert, logs, ragContext)
	observe.End(lspan, observe.ErrText(err), attribute.Bool("llm.escalate_requested", err == nil && local.Escalate))
	if err != nil {
		log.Printf("a2a: triage %q local model: %v", q.display, err)
		if aiops.IsLLMUnavailable(err) {
			return res, errors.New("the local model is unavailable right now")
		}
		return res, errors.New("the local model could not summarize this request")
	}
	local = h.maskResult(local)
	res.Summary, res.Confidence, res.AnalyzedBy = local.Summary, local.Confidence, "local"

	// Only the local model's own request counts (no always_cloud list).
	escalate, reason := aiops.ShouldEscalate(name, local, nil)
	res.EscalationWanted, res.EscalationReason = escalate, reason
	if !escalate {
		return res, nil
	}
	switch {
	case !opt.allowEscalation:
		res.EscalationSkipped = "cloud escalation is off for A2A"
		return res, nil
	case len(route.escalations) == 0:
		res.EscalationSkipped = "no escalation target is configured"
		return res, nil
	}
	gate := h.newEscalationGate(alert, route)
	steps, allowed, why := gate.check(reason)
	if !allowed {
		res.EscalationSkipped = why
		return res, nil
	}
	if !h.allowEscalation() {
		h.metrics.IncEscalationRateLimitedTotal(steps[0].display)
		h.auditEscalationRateLimited(alert, reason)
		res.EscalationSkipped = "the hourly escalation limit is reached"
		return res, nil
	}
	cloudResult, step, cloudErr := h.runEscalationTraced(ctx, steps, alert, logs, ragContext, reason)
	if cloudErr != nil {
		log.Printf("a2a: triage %q escalation failed, keeping the local result: %v", q.display, cloudErr)
		res.EscalationSkipped = "the escalation target failed; this is the local result"
		return res, nil
	}
	cloudResult = h.maskResult(cloudResult)
	res.Summary, res.Confidence = cloudResult.Summary, cloudResult.Confidence
	res.AnalyzedBy, res.EscalatedTo = "cloud", step.display
	return res, nil
}

// errorExcerpt joins the error lines of logs (already masked) newest
// last, keeping the tail when it runs over max runes. Lines are masked
// again here so the excerpt is safe whatever rag.mask_log_excerpt says.
func errorExcerpt(logs []aiops.LogEntry, max int) string {
	var b strings.Builder
	for _, l := range logs {
		if !errorLine.MatchString(l.Line) {
			continue
		}
		line := mask.RedactLikelyCredentials(strings.TrimRight(l.Line, "\r\n"))
		if !l.Timestamp.IsZero() {
			fmt.Fprintf(&b, "%s %s\n", l.Timestamp.UTC().Format(time.RFC3339), line)
		} else {
			b.WriteString(line + "\n")
		}
	}
	s := strings.TrimRight(b.String(), "\n")
	if utf8.RuneCountInString(s) > max {
		rs := []rune(s)
		s = "…" + string(rs[len(rs)-(max-1):])
	}
	return s
}
