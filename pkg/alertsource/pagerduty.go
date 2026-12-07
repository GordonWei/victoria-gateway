package alertsource

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// pdEvent is a PagerDuty Events API v2 event, the body of
// POST https://events.pagerduty.com/v2/enqueue. Field set and rules
// (payload, payload.summary/source/severity required on trigger;
// dedup_key required on acknowledge/resolve) from
// https://developer.pagerduty.com/docs/send-alert-event and
// https://developer.pagerduty.com/api-reference/368ae3d938c9e-send-an-event-to-pager-duty
// (checked 2026-12-07).
type pdEvent struct {
	RoutingKey  string `json:"routing_key"`
	EventAction string `json:"event_action"`
	DedupKey    string `json:"dedup_key"`
	Client      string `json:"client"`
	ClientURL   string `json:"client_url"`
	Payload     *struct {
		Summary       string          `json:"summary"`
		Source        string          `json:"source"`
		Severity      string          `json:"severity"`
		Timestamp     string          `json:"timestamp"`
		Component     string          `json:"component"`
		Group         string          `json:"group"`
		Class         string          `json:"class"`
		CustomDetails json.RawMessage `json:"custom_details"`
	} `json:"payload"`
}

// PagerDuty handles POST /webhook/pagerduty: Events API v2 events.
type PagerDuty struct {
	Cfg config.PagerDutySourceConfig
	Now func() time.Time
}

// Parse converts one event. A trigger missing payload.source is refused
// with 400, as PagerDuty itself refuses it: source is a required field of
// the API, so a sender that omits it is broken, not merely unusual — and
// it is the field the gateway takes the host from. acknowledge is
// accepted and ignored (nothing new to analyze, and the episode is not
// over).
func (p PagerDuty) Parse(body []byte) (*aiops.WebhookPayload, error) {
	root, err := decodeJSON(body)
	if err != nil {
		return nil, fmt.Errorf("pagerduty: unmarshal: %w", err)
	}
	var ev pdEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, fmt.Errorf("pagerduty: unmarshal: %w", err)
	}
	if len(p.Cfg.RoutingKeys) > 0 && !anyEqual(p.Cfg.RoutingKeys, ev.RoutingKey) {
		return nil, forbidden("pagerduty: routing_key is not one of alert_sources.pagerduty.routing_keys")
	}
	switch ev.EventAction {
	case "acknowledge":
		return emptyPayload("pagerduty/events-v2"), nil
	case "resolve":
		if ev.DedupKey == "" {
			return nil, fmt.Errorf("pagerduty: resolve without dedup_key")
		}
		a := builtAlert(SourcePagerDuty, "resolved", ev.DedupKey, nowFn(p.Now)(), map[string]string{"alertname": "pagerduty resolve"}, map[string]string{}, "")
		return payloadOf("pagerduty/events-v2", "", a), nil
	case "trigger":
	default:
		return nil, fmt.Errorf("pagerduty: event_action %q is not trigger, acknowledge or resolve (change events are not supported)", ev.EventAction)
	}
	pl := ev.Payload
	if pl == nil || pl.Summary == "" || pl.Source == "" {
		return nil, fmt.Errorf("pagerduty: trigger needs payload.summary and payload.source (required by Events API v2; source becomes the host)")
	}

	labels := map[string]string{"alertname": pl.Summary, "host": pl.Source}
	setIf(labels, "severity", pl.Severity)
	setIf(labels, "component", pl.Component)
	setIf(labels, "group", pl.Group)
	setIf(labels, "class", pl.Class)
	ann := map[string]string{"summary": pl.Summary}
	if d := strings.TrimSpace(string(pl.CustomDetails)); d != "" && d != "null" {
		ann["custom_details"] = d
	}
	setIf(ann, "pagerduty_client", ev.Client)
	applyOverrides(root, p.Cfg.SourceOverrides, labels, ann)

	startsAt := nowFn(p.Now)()
	if t, err := parseLooseTime(pl.Timestamp); err == nil {
		startsAt = t
	}
	// With no dedup_key PagerDuty makes one up and returns it; the
	// gateway's response can't carry it, so a stable hash of the labels is
	// used instead: retries of the same event still dedup, but a resolve
	// can only clear it if the sender set dedup_key in the first place.
	a := builtAlert(SourcePagerDuty, "firing", ev.DedupKey, startsAt, labels, ann, ev.ClientURL)
	return payloadOf("pagerduty/events-v2", "", a), nil
}

// pdV3Webhook is a PagerDuty Webhooks v3 delivery. Shape from
// https://developer.pagerduty.com/docs/webhooks-v3-overview and
// https://developer.pagerduty.com/docs/verifying-webhook-signatures
// (checked 2026-12-07).
type pdV3Webhook struct {
	Event struct {
		ID           string `json:"id"`
		EventType    string `json:"event_type"`
		ResourceType string `json:"resource_type"`
		OccurredAt   string `json:"occurred_at"`
		Data         struct {
			ID          string `json:"id"`
			Type        string `json:"type"`
			HTMLURL     string `json:"html_url"`
			Number      int64  `json:"number"`
			Status      string `json:"status"`
			IncidentKey string `json:"incident_key"`
			CreatedAt   string `json:"created_at"`
			Title       string `json:"title"`
			Urgency     string `json:"urgency"`
			Service     struct {
				Summary string `json:"summary"`
			} `json:"service"`
			Priority *struct {
				Summary string `json:"summary"`
			} `json:"priority"`
		} `json:"data"`
	} `json:"event"`
}

// PagerDutyV3 handles POST /webhook/pagerduty/v3.
type PagerDutyV3 struct {
	Cfg config.PagerDutyV3SourceConfig
	Now func() time.Time
}

// pdSignatureHeader carries "v1=<hex HMAC-SHA256 of the raw body>",
// comma-separated when PagerDuty signs with more than one secret.
const pdSignatureHeader = "X-PagerDuty-Signature"

// VerifySignature checks the X-PagerDuty-Signature header against every
// configured secret, in constant time per comparison.
func (p PagerDutyV3) VerifySignature(h http.Header, body []byte) error {
	raw := h.Get(pdSignatureHeader)
	if raw == "" {
		return forbidden("pagerduty-v3: missing %s header", pdSignatureHeader)
	}
	for _, secret := range p.Cfg.SigningSecrets {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		want := []byte("v1=" + hex.EncodeToString(mac.Sum(nil)))
		for _, got := range strings.Split(raw, ",") {
			if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), want) == 1 {
				return nil
			}
		}
	}
	return forbidden("pagerduty-v3: %s does not match any signing secret", pdSignatureHeader)
}

// Parse converts a verified delivery (call VerifySignature first).
// incident.triggered and incident.reopened become firing alerts,
// incident.resolved a resolved one; every other event type, including
// the pagey.ping a new subscription sends, is accepted and ignored.
//
// A v3 incident says which PagerDuty service it is on, not which machine:
// the event source of the alerts behind it is not in the webhook. With no
// labels override mapping host (or namespace+pod), its alerts arrive
// without an identity and come back as error entries, the same as an
// Alertmanager alert without a host label.
func (p PagerDutyV3) Parse(body []byte) (*aiops.WebhookPayload, error) {
	root, err := decodeJSON(body)
	if err != nil {
		return nil, fmt.Errorf("pagerduty-v3: unmarshal: %w", err)
	}
	var w pdV3Webhook
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("pagerduty-v3: unmarshal: %w", err)
	}
	ev := w.Event
	var status string
	switch ev.EventType {
	case "incident.triggered", "incident.reopened":
		status = "firing"
	case "incident.resolved":
		status = "resolved"
	case "":
		return nil, fmt.Errorf("pagerduty-v3: event.event_type is empty (is this a Webhooks v3 body?)")
	default:
		log.Printf("webhook/pagerduty-v3: ignoring event %s (%s)", ev.EventType, ev.ID)
		return emptyPayload("pagerduty/webhooks-v3"), nil
	}
	d := ev.Data
	if d.ID == "" || d.Title == "" {
		return nil, fmt.Errorf("pagerduty-v3: %s without event.data.id/title", ev.EventType)
	}
	labels := map[string]string{"alertname": d.Title}
	setIf(labels, "pagerduty_service", d.Service.Summary)
	setIf(labels, "urgency", d.Urgency)
	if d.Priority != nil {
		setIf(labels, "priority", d.Priority.Summary)
	}
	ann := map[string]string{"summary": d.Title}
	setIf(ann, "pagerduty_incident_url", d.HTMLURL)
	if d.Number > 0 {
		ann["pagerduty_incident_number"] = fmt.Sprint(d.Number)
	}
	applyOverrides(root, p.Cfg.SourceOverrides, labels, ann)

	startsAt := nowFn(p.Now)()
	for _, raw := range []string{d.CreatedAt, ev.OccurredAt} {
		if t, err := parseLooseTime(raw); err == nil {
			startsAt = t
			break
		}
	}
	a := builtAlert(SourcePagerDutyV3, status, d.ID, startsAt, labels, ann, d.HTMLURL)
	return payloadOf("pagerduty/webhooks-v3", "", a), nil
}

func anyEqual(list []string, v string) bool {
	for _, s := range list {
		if subtle.ConstantTimeCompare([]byte(s), []byte(v)) == 1 {
			return true
		}
	}
	return false
}

// BuiltinSecrets lists the secrets the built-in sources hold (PagerDuty
// routing keys and v3 signing secrets), sorted, for redaction.
func BuiltinSecrets(ac *config.AlertSourcesConfig) []string {
	if ac == nil || ac.PagerDuty == nil {
		return nil
	}
	out := append([]string(nil), ac.PagerDuty.RoutingKeys...)
	if v3 := ac.PagerDuty.WebhooksV3; v3 != nil {
		out = append(out, v3.SigningSecrets...)
	}
	sort.Strings(out)
	return out
}
