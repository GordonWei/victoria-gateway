package main

import (
	"context"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
)

// lookbackAnnotation lets one alert rule ask for a longer (or shorter) log
// window than loki.lookback_sec. A rule like "more than 30 error lines in
// [10m], for 5m" fires up to 15 minutes after the first error line, so the
// global 5-minute lookback before startsAt can miss the whole incident
// (2026-12-08: a 3-minute gitea DB outage ended a minute before VG's window
// began). Setting vg_lookback: 15m on that rule fixes it for that rule only.
const lookbackAnnotation = "vg_lookback"

const (
	minAlertLookback = time.Minute
	maxAlertLookback = 24 * time.Hour
)

// errorFetchFactor is how many times the configured limit is fetched so
// error lines can be picked out of a busy window instead of being pushed
// out by the newest info lines; maxErrorFetch caps that fetch.
const (
	errorFetchFactor = 5
	maxErrorFetch    = 5000
)

// alertLookback is the log window before startsAt for alert: its
// vg_lookback annotation when that parses as a Go duration within
// [1m, 24h], else def.
func alertLookback(alert aiops.Alert, def time.Duration) time.Duration {
	v := strings.TrimSpace(alert.Annotations[lookbackAnnotation])
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	if d < minAlertLookback {
		return minAlertLookback
	}
	if d > maxAlertLookback {
		return maxAlertLookback
	}
	return d
}

// queryLogsErrorsFirst fetches up to errorFetchFactor×limit entries and
// keeps at most limit of them with aiops.SelectLogLines.
func queryLogsErrorsFirst(ctx context.Context, src aiops.LogSource, id aiops.LogIdentity, start, end time.Time, limit int) ([]aiops.LogEntry, int, error) {
	fetch := limit
	if limit > 0 {
		fetch = limit * errorFetchFactor
		if fetch > maxErrorFetch {
			fetch = maxErrorFetch
		}
		if fetch < limit {
			fetch = limit
		}
	}
	logs, err := src.QueryRange(ctx, id, start, end, fetch)
	if err != nil {
		return nil, 0, err
	}
	kept, errs := aiops.SelectLogLines(logs, limit)
	return kept, errs, nil
}
