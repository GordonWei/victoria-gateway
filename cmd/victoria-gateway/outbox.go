package main

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/outbox"
)

// outboxMaxAge is how old an unfinished analysis may be and still get
// re-run at start. Past it, the alert has most likely resolved or been
// redelivered by Alertmanager's repeat_interval already, and analyzing a
// many-hours-old snapshot would push a stale result as if it were news.
const outboxMaxAge = 6 * time.Hour

// outboxMaxAttempts bounds how many starts re-run one analysis. An
// alert that keeps getting cut short (or crashes the process) must not
// be replayed forever.
const outboxMaxAttempts = 3

// outboxWriteTimeout bounds each outbox write so a slow database can't
// hold up the 202.
const outboxWriteTimeout = 3 * time.Second

// outboxAdd records an accepted alert before the 202 goes out and
// returns its id, or 0 when the outbox is off or the write failed. A
// failed write only costs restart protection for this one alert; the
// analysis itself still runs.
func (h *handler) outboxAdd(ctx context.Context, alert aiops.Alert) int64 {
	if h.outbox == nil {
		return 0
	}
	body, err := json.Marshal(alert)
	if err != nil {
		log.Printf("outbox: encode alert %q: %v", alert.Labels["alertname"], err)
		h.metrics.IncOutboxTotal("write_failed")
		return 0
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), outboxWriteTimeout)
	defer cancel()
	id, err := h.outbox.Add(ctx, alert.Fingerprint, body)
	if err != nil {
		log.Printf("outbox: %v (alert %q is analyzed without restart protection)", err, alert.Labels["alertname"])
		h.metrics.IncOutboxTotal("write_failed")
		return 0
	}
	return id
}

// outboxDone removes a finished analysis. id 0 means it was never
// recorded. A failed delete means the analysis runs once more at the
// next start: a possible duplicate notification, logged here so it can
// be explained.
func (h *handler) outboxDone(id int64) {
	if h.outbox == nil || id == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), outboxWriteTimeout)
	defer cancel()
	if err := h.outbox.Done(ctx, id); err != nil {
		log.Printf("outbox: %v (the analysis finished, but the next start will run it again)", err)
	}
}

// dispatchAsync runs one analysis in the background, tracked by
// inFlight so shutdown waits for it, and removes its outbox row only
// once the analysis has actually finished. If the process is stopped
// first, the row stays and replayOutbox picks it up.
func (h *handler) dispatchAsync(alert aiops.Alert, outboxID int64) {
	h.inFlight.Add(1)
	go func() {
		defer h.inFlight.Done()
		h.processAlert(alert)
		h.outboxDone(outboxID)
	}()
}

// replayOutbox re-runs, once at start, every analysis a previous process
// accepted but didn't finish. Each one also claims its fingerprint, so a
// redelivery from Alertmanager arriving at the same time is deduped
// instead of analyzed twice.
func (h *handler) replayOutbox(ctx context.Context) {
	items, err := h.outbox.Pending(ctx)
	if err != nil {
		log.Printf("outbox: could not read unfinished analyses, none re-run: %v", err)
		return
	}
	if len(items) == 0 {
		return
	}
	log.Printf("outbox: %d analysis(es) a restart cut short", len(items))
	h.replayItems(ctx, items, true)
}

// replayItems re-runs (or gives up on) each unfinished analysis. bump
// says whether to count the attempt here; with ha.enabled the claim that
// produced items has already counted it.
func (h *handler) replayItems(ctx context.Context, items []outbox.Item, bump bool) {
	now := time.Now()
	for _, it := range items {
		if ctx.Err() != nil {
			return
		}
		drop := ""
		var alert aiops.Alert
		switch {
		case now.Sub(it.ReceivedAt) > outboxMaxAge:
			drop = "stale"
		case it.Attempts >= outboxMaxAttempts:
			drop = "attempts"
		default:
			if err := json.Unmarshal(it.Alert, &alert); err != nil {
				drop = "corrupt"
			}
		}
		if drop != "" {
			log.Printf("outbox: giving up on #%d (fingerprint=%s, received %s, %d re-run(s)): %s",
				it.ID, it.Fingerprint, it.ReceivedAt.Format(time.RFC3339), it.Attempts, drop)
			h.metrics.IncOutboxTotal("dropped_" + drop)
			h.outboxDone(it.ID)
			continue
		}
		if bump {
			if err := h.outbox.Bump(ctx, it.ID); err != nil {
				log.Printf("outbox: %v", err)
			}
		}
		h.claimFingerprint(alert.Fingerprint)
		log.Printf("outbox: re-running %q (fingerprint=%s, received %s)", alert.Labels["alertname"], alert.Fingerprint, it.ReceivedAt.Format(time.RFC3339))
		h.metrics.IncOutboxTotal("replayed")
		h.dispatchAsync(alert, it.ID)
	}
}
