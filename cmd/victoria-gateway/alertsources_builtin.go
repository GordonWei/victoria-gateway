package main

import (
	"fmt"
	"log"
	"net/http"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/alertsource"
	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// newSNSVerifier builds the SNS signature verifier for /webhook/cloudwatch.
// A variable so tests can hand it a fake certificate server and test CA.
var newSNSVerifier = func() *alertsource.SNSVerifier { return &alertsource.SNSVerifier{} }

// registerBuiltinAlertSources adds the hosted-monitoring endpoints that
// are switched on. Each goes through handleAlertWebhook like the others,
// so webhook_auth, the body size limit, dedup and metrics apply the
// same way; the source identifier passed along is the one in
// alertsource.Source*.
func registerBuiltinAlertSources(mux *http.ServeMux, h *handler, ac *config.AlertSourcesConfig) {
	route := func(path, source string, parse func([]byte) (*aiops.WebhookPayload, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			h.handleAlertWebhook(w, r, source, parse)
		})
		log.Printf("alert sources: POST %s enabled", path)
	}
	if c := ac.CloudWatch; c != nil && c.Enabled {
		cw := &alertsource.CloudWatch{Cfg: *c, Verifier: newSNSVerifier()}
		route("/webhook/cloudwatch", alertsource.SourceCloudWatch, cw.Parse)
	}
	if c := ac.GCPMonitoring; c != nil && c.Enabled {
		route("/webhook/gcp-monitoring", alertsource.SourceGCPMonitoring, alertsource.GCPMonitoring{Cfg: *c}.Parse)
	}
	if c := ac.AzureMonitor; c != nil && c.Enabled {
		route("/webhook/azure-monitor", alertsource.SourceAzureMonitor, alertsource.AzureMonitor{Cfg: *c}.Parse)
	}
	if c := ac.PagerDuty; c != nil {
		if c.Enabled {
			parse := alertsource.PagerDuty{Cfg: *c}.Parse
			route("/webhook/pagerduty", alertsource.SourcePagerDuty, parse)
			// Senders that only let you replace PagerDuty's base URL
			// append the API path themselves.
			route("/webhook/pagerduty/v2/enqueue", alertsource.SourcePagerDuty, parse)
		}
		if v3 := c.WebhooksV3; v3 != nil && v3.Enabled {
			src := alertsource.PagerDutyV3{Cfg: *v3}
			mux.HandleFunc("/webhook/pagerduty/v3", func(w http.ResponseWriter, r *http.Request) {
				// The signature covers the raw body, which only
				// handleAlertWebhook reads (after auth and the size cap),
				// so the check runs inside the parse step.
				h.handleAlertWebhook(w, r, alertsource.SourcePagerDutyV3, func(body []byte) (*aiops.WebhookPayload, error) {
					if err := src.VerifySignature(r.Header, body); err != nil {
						return nil, err
					}
					return src.Parse(body)
				})
			})
			log.Printf("alert sources: POST /webhook/pagerduty/v3 enabled")
		}
	}
}

// alertSourceChecks is the doctor's list of enabled alert endpoints. It
// probes nothing (the senders call in, the gateway never calls them);
// it shows what is reachable and how each one is authenticated. Nothing
// is listed unless alert_sources is set, so other configs print the
// same report as before.
func alertSourceChecks(cfg *config.Config) []checkResult {
	ac := cfg.AlertSources
	if ac == nil {
		return nil
	}
	auth := "no webhook_auth: anyone who can reach it can post alerts"
	if cfg.WebhookAuth != nil {
		auth = "webhook_auth basic auth"
	}
	line := func(path, detail string) checkResult {
		return checkResult{Category: "alert source", Name: "POST " + path, Status: statusOK, Detail: detail}
	}
	out := []checkResult{line("/webhook/alertmanager", "always on; "+auth)}
	if ac.Grafana != nil && ac.Grafana.Enabled {
		out = append(out, line("/webhook/grafana", "Grafana Alerting; "+auth))
	}
	for _, g := range ac.Generic {
		out = append(out, line("/webhook/generic/"+g.Name, "generic JSON; "+auth))
	}
	if c := ac.CloudWatch; c != nil && c.Enabled {
		id := c.InsufficientData
		if id == "" {
			id = "ignore"
		}
		out = append(out, line("/webhook/cloudwatch", fmt.Sprintf("CloudWatch via SNS; SNS signature verified, %d allowed topic(s), INSUFFICIENT_DATA=%s; %s", len(c.AllowedTopicARNs), id, auth)))
	}
	if c := ac.GCPMonitoring; c != nil && c.Enabled {
		out = append(out, line("/webhook/gcp-monitoring", "Google Cloud Monitoring webhook; "+auth))
	}
	if c := ac.AzureMonitor; c != nil && c.Enabled {
		out = append(out, line("/webhook/azure-monitor", "Azure Monitor common alert schema; "+auth))
	}
	if c := ac.PagerDuty; c != nil {
		if c.Enabled {
			keys := "any routing_key"
			if n := len(c.RoutingKeys); n > 0 {
				keys = fmt.Sprintf("%d allowed routing_key(s)", n)
			}
			out = append(out, line("/webhook/pagerduty", "PagerDuty Events API v2 (also /v2/enqueue); "+keys+"; "+auth))
		}
		if v3 := c.WebhooksV3; v3 != nil && v3.Enabled {
			out = append(out, line("/webhook/pagerduty/v3", fmt.Sprintf("PagerDuty Webhooks v3; HMAC signature verified with %d secret(s); %s", len(v3.SigningSecrets), auth)))
		}
	}
	return out
}
