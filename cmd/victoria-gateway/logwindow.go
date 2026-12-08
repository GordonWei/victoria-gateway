package main

import (
	"context"
	"regexp"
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

// errorLine matches what an operator would call an error line in the
// common log formats: a level word, Gitea/Go-style [E]/[F] tags,
// level=error key-values, panics and tracebacks, and HTTP 5xx text.
var errorLine = regexp.MustCompile(`(?i)\b(error|err|fatal|panic|exception|critical|crit|failed|failure|traceback)\b|\[(e|f|error|fatal)\]|level=(error|fatal|crit)|\b5\d\d internal server error\b`)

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
// keeps at most limit of them: every error line first (the newest ones if
// there are more than limit), then the newest other lines. The kept
// entries stay in the order the backend returned them.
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
	kept, errs := keepErrorsFirst(logs, limit)
	return kept, errs, nil
}

// keepErrorsFirst returns at most limit entries of logs, error lines
// first, and how many error lines logs had. limit <= 0 keeps everything.
func keepErrorsFirst(logs []aiops.LogEntry, limit int) ([]aiops.LogEntry, int) {
	isErr := make([]bool, len(logs))
	errs := 0
	for i, e := range logs {
		if errorLine.MatchString(e.Line) {
			isErr[i] = true
			errs++
		}
	}
	if limit <= 0 || len(logs) <= limit {
		return logs, errs
	}

	// "Newest" by timestamp, so it doesn't matter whether the backend
	// returned oldest-first or newest-first.
	keep := make([]bool, len(logs))
	pick := func(want bool, n int) int {
		for n > 0 {
			best := -1
			for i, e := range logs {
				if keep[i] || isErr[i] != want {
					continue
				}
				if best < 0 || e.Timestamp.After(logs[best].Timestamp) {
					best = i
				}
			}
			if best < 0 {
				break
			}
			keep[best] = true
			n--
		}
		return n
	}
	left := pick(true, limit)
	pick(false, left)

	out := make([]aiops.LogEntry, 0, limit)
	for i, e := range logs {
		if keep[i] {
			out = append(out, e)
		}
	}
	return out, errs
}
