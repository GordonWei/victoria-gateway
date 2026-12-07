package alertsource

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// Source identifiers of the built-in hosted-monitoring sources. They are
// what the webhook handler logs and passes around as the alert's source,
// the same role "alertmanager", "grafana" and "generic/<name>" play, and
// the prefix of every fingerprint the source produces.
const (
	SourceCloudWatch    = "cloudwatch"
	SourceGCPMonitoring = "gcp-monitoring"
	SourceAzureMonitor  = "azure-monitor"
	SourcePagerDuty     = "pagerduty"
	SourcePagerDutyV3   = "pagerduty-v3"
)

// StatusError is a parse error that should be answered with a status
// other than 400: 403 for a failed signature or a topic/routing key that
// isn't allowed, 502 when the gateway couldn't reach the provider (an
// SNS signing certificate or subscription URL), which senders retry.
type StatusError struct {
	Code int
	Err  error
}

func (e *StatusError) Error() string   { return e.Err.Error() }
func (e *StatusError) Unwrap() error   { return e.Err }
func (e *StatusError) HTTPStatus() int { return e.Code }

func forbidden(format string, args ...any) error {
	return &StatusError{Code: http.StatusForbidden, Err: fmt.Errorf(format, args...)}
}

func badGateway(format string, args ...any) error {
	return &StatusError{Code: http.StatusBadGateway, Err: fmt.Errorf(format, args...)}
}

// HTTPStatus returns the status a parse error should be answered with:
// the StatusError's code, or 400.
func HTTPStatus(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return http.StatusBadRequest
}

// emptyPayload is what a delivery that carries no alert becomes (an SNS
// subscription confirmation, a PagerDuty acknowledge, a CloudWatch
// INSUFFICIENT_DATA set to ignore): accepted, nothing to analyze.
func emptyPayload(version string) *aiops.WebhookPayload {
	return &aiops.WebhookPayload{Version: version, Status: "resolved"}
}

func decodeJSON(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	return root, nil
}

// applyOverrides adds the operator's static labels, then the labels and
// annotations read from root by path. A mapped path that is absent or
// empty in this payload leaves the built-in value alone.
func applyOverrides(root any, ov config.SourceOverrides, labels, ann map[string]string) {
	for k, v := range ov.StaticLabels {
		labels[k] = v
	}
	for k, path := range ov.Labels {
		if v, ok := lookupString(root, path); ok && v != "" {
			labels[k] = v
		}
	}
	for k, path := range ov.Annotations {
		if v, ok := lookupString(root, path); ok && v != "" {
			ann[k] = v
		}
	}
}

// builtAlert assembles the alert every built-in source returns.
func builtAlert(source, status, fp string, startsAt time.Time, labels, ann map[string]string, generatorURL string) aiops.Alert {
	if fp == "" {
		fp = labelFingerprint(labels)
	}
	return aiops.Alert{
		Status:       status,
		Labels:       labels,
		Annotations:  ann,
		StartsAt:     startsAt.UTC().Format(time.RFC3339),
		EndsAt:       "0001-01-01T00:00:00Z",
		GeneratorURL: generatorURL,
		Fingerprint:  source + ":" + fp,
	}
}

func payloadOf(version, receiver string, a aiops.Alert) *aiops.WebhookPayload {
	return &aiops.WebhookPayload{Version: version, Receiver: receiver, Status: a.Status, Alerts: []aiops.Alert{a}}
}

// parseLooseTime reads the timestamp spellings the providers use:
// RFC 3339 with any fraction, and the "+0000" offset without a colon
// that CloudWatch and PagerDuty's examples use.
func parseLooseTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999-0700", "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized timestamp %q", raw)
}

func setIf(m map[string]string, k, v string) {
	if v != "" {
		m[k] = v
	}
}

func nowFn(f func() time.Time) func() time.Time {
	if f != nil {
		return f
	}
	return time.Now
}
