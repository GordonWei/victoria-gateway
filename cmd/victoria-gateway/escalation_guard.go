package main

// escalation_guard.go holds the two checks that can keep an alert off an
// escalation target it would otherwise use:
//
//   - allowed_sources on a target: only alerts that arrived on one of the
//     listed webhooks may escalate there. Routing labels come from whoever
//     sends the alert, so without this a sender on a generic or Grafana
//     webhook can craft labels that pick an expensive route.
//   - escalation.skip_if_recently_confirmed: an alert whose (alertname,
//     host) a person confirmed within the last N hours stays local.
//
// Both run at the moment an escalation would happen (cloud-first,
// local-unavailable, the local model or Jev asking), never on alerts that
// weren't going to escalate anyway, so an unchanged config logs nothing
// new and makes no extra database query.

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/i18n"
	"github.com/gordonwei/victoria-gateway/pkg/maintenance"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

// alertSourceID turns handleAlertWebhook's source name into the
// identifier allowed_sources uses: "generic/zabbix" (the URL-path form
// the log lines use) becomes "generic:zabbix"; everything else is already
// its own identifier.
func alertSourceID(source string) string {
	if name, ok := strings.CutPrefix(source, "generic/"); ok {
		return config.SourceGenericPrefix + name
	}
	return source
}

// allows reports whether an alert from source may escalate to this step.
// A step without allowed_sources takes every source, including "" (an
// alert from before sources were recorded, e.g. an old outbox row); a
// restricted step takes only the sources it lists, so "" is refused.
func (s escalationStep) allows(source string) bool {
	if s.allowedSources == nil {
		return true
	}
	for _, a := range s.allowedSources {
		if a == source {
			return true
		}
	}
	return false
}

// splitBySource partitions a route's chain into the steps source may use
// (order kept) and the ones it may not.
func splitBySource(steps []escalationStep, source string) (allowed, denied []escalationStep) {
	for _, s := range steps {
		if s.allows(source) {
			allowed = append(allowed, s)
		} else {
			denied = append(denied, s)
		}
	}
	return allowed, denied
}

func stepDisplays(steps []escalationStep) string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = s.display
	}
	return strings.Join(names, ",")
}

// escalationGate is one alert's view of its route's escalation chain
// after allowed_sources, plus the recently-confirmed check, evaluated at
// most once per alert.
type escalationGate struct {
	h       *handler
	alert   aiops.Alert // masked copy, same as what would go to the cloud
	route   alertRoute
	allowed []escalationStep
	denied  []escalationStep

	confirmedChecked bool
	confirmed        bool
	confirmedRec     rag.Record

	// note is set when the recently-confirmed rule kept this alert local:
	// the line its notification gets.
	note string
}

func (h *handler) newEscalationGate(alert aiops.Alert, route alertRoute) *escalationGate {
	allowed, denied := splitBySource(route.escalations, alert.Source)
	return &escalationGate{h: h, alert: alert, route: route, allowed: allowed, denied: denied}
}

// check is called when an alert is about to escalate for reason. It
// returns the steps it may use, or ok=false and a short "why not" for
// log/error text. Order: allowed_sources first (if it leaves nothing,
// the recently-confirmed rule has nothing to skip and isn't consulted),
// then the recently-confirmed rule, then — only if the escalation goes
// ahead — a record of any steps allowed_sources removed from the chain.
func (g *escalationGate) check(reason string) (steps []escalationStep, ok bool, why string) {
	alertName := g.alert.Labels["alertname"]
	if len(g.allowed) == 0 {
		g.h.reportSourceDenied(g.alert, reason, g.denied)
		why = fmt.Sprintf("source %q is not allowed to use any escalation target of this route", sourceForLog(g.alert.Source))
		return nil, false, why
	}
	if rec, hit := g.recentlyConfirmed(); hit {
		within := g.h.escalation.SkipIfRecentlyConfirmed.WithinHours
		log.Printf("aiops: alert %q (%s) would escalate (%s) but the same alertname and host were confirmed by a person %s ago (incident %d, escalation.skip_if_recently_confirmed.within_hours=%d); analyzing locally only",
			alertName, rec.Host, reason, time.Since(rec.ConfirmedAt).Round(time.Minute), rec.ID, within)
		g.h.metrics.IncEscalationSkippedRecentlyConfirmedTotal(g.route.metricLabel())
		g.h.auditAlertAction("escalation.skipped_recently_confirmed", g.alert,
			fmt.Sprintf("reason=%q confirmed_incident=%d confirmed_at=%s within_hours=%d", reason, rec.ID, rec.ConfirmedAt.UTC().Format(time.RFC3339), within))
		g.note = i18n.Tf(g.h.summaryLanguage(), "同一告警與主機在 %d 小時內已由人工確認過（incident %d），這次只用本地模型分析，未升級。", within, rec.ID)
		return nil, false, fmt.Sprintf("the same alertname and host were confirmed within %dh", within)
	}
	if len(g.denied) > 0 {
		g.h.reportSourceDenied(g.alert, reason, g.denied)
		g.denied = nil // report a partial chain once per alert
	}
	return g.allowed, true, ""
}

// recentlyConfirmed looks up the confirmed-incident history once per
// alert. Off, bypassed, no store, or a failed lookup all mean "no": the
// rule can only ever remove an escalation, so when it can't tell, the
// alert gets today's behavior.
func (g *escalationGate) recentlyConfirmed() (rag.Record, bool) {
	if g.confirmedChecked {
		return g.confirmedRec, g.confirmed
	}
	g.confirmedChecked = true
	s := g.h.escalation.SkipIfRecentlyConfirmed
	window := s.Window()
	if window == 0 {
		return rag.Record{}, false
	}
	alertName := g.alert.Labels["alertname"]
	for _, m := range s.Bypass {
		if maintenance.MatchLabels(m, g.alert.Labels) {
			log.Printf("aiops: alert %q matches escalation.skip_if_recently_confirmed.bypass; not checking for a recent confirmation", alertName)
			return rag.Record{}, false
		}
	}
	rc, ok := g.h.rag.(rag.RecentConfirmer)
	if !ok {
		// Config validation requires rag.enabled, so this means a store
		// that can't answer (a test fake); say so rather than pretend.
		log.Printf("aiops: escalation.skip_if_recently_confirmed is set but the RAG store can't look up confirmations; escalating as usual")
		return rag.Record{}, false
	}
	host, _, _ := g.alert.AffectedIdentity()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec, found, err := rc.LatestConfirmedSince(ctx, alertName, host, time.Now().Add(-window))
	if err != nil {
		log.Printf("aiops: alert %q: checking for a recent confirmation failed, escalating as usual: %v", alertName, err)
		return rag.Record{}, false
	}
	g.confirmed, g.confirmedRec = found, rec
	return rec, found
}

func sourceForLog(source string) string {
	if source == "" {
		return "unknown"
	}
	return source
}

// reportSourceDenied logs, counts and audits the targets allowed_sources
// kept this alert away from.
func (h *handler) reportSourceDenied(alert aiops.Alert, reason string, denied []escalationStep) {
	if len(denied) == 0 {
		return
	}
	src := sourceForLog(alert.Source)
	log.Printf("aiops: alert %q from source %q skips escalation target(s) %s (%s): not in their allowed_sources",
		alert.Labels["alertname"], src, stepDisplays(denied), reason)
	for _, s := range denied {
		h.metrics.IncEscalationSourceDeniedTotal(s.display)
	}
	h.auditAlertAction("escalation.source_denied", alert,
		fmt.Sprintf("reason=%q source=%q targets=%q", reason, src, stepDisplays(denied)))
}

// escalationGuardDescriptions describes, one line each, every
// allowed_sources restriction and the recently-confirmed rule — shared by
// the startup banner and doctor. Empty for a config that uses neither.
func escalationGuardDescriptions(cfg *config.Config) (targets []config.LabeledCloud, lines []string, confirmed string) {
	for _, t := range cfg.EscalationTargetBlocks() {
		if t.Cloud.AllowedSources == nil {
			continue
		}
		targets = append(targets, t)
		lines = append(lines, "only alerts from "+strings.Join(t.Cloud.AllowedSources, ", ")+" may escalate here; other sources skip to the next target in the route's chain, or stay local")
	}
	if s := cfg.Escalation.SkipIfRecentlyConfirmed; s.Window() > 0 {
		confirmed = fmt.Sprintf("an alert whose alertname and host a person confirmed in the last %dh stays on the local model (always_cloud and model-requested escalation alike; the Telegram and Slack escalate buttons still work)", s.WithinHours)
		if n := len(s.Bypass); n > 0 {
			confirmed += fmt.Sprintf("; %d bypass matcher set(s) escalate as usual", n)
		}
	}
	return targets, lines, confirmed
}

// escalationGuardNotes is escalationGuardDescriptions for startupNotes.
func escalationGuardNotes(cfg *config.Config) []string {
	targets, lines, confirmed := escalationGuardDescriptions(cfg)
	var notes []string
	for i, t := range targets {
		notes = append(notes, t.Label+".allowed_sources: "+lines[i])
	}
	if len(targets) > 0 && cfg.CloudOnly() {
		notes = append(notes, "⚠️  allowed_sources is set on a cloud-only gateway: an alert whose source no target allows gets an error instead of an answer")
	}
	if confirmed != "" {
		notes = append(notes, "escalation.skip_if_recently_confirmed: "+confirmed)
	}
	return notes
}

// escalationGuardChecks is escalationGuardDescriptions for doctor: one
// OK line per restricted target and one for the recently-confirmed rule,
// nothing at all when neither is configured.
func escalationGuardChecks(cfg *config.Config) []checkResult {
	targets, lines, confirmed := escalationGuardDescriptions(cfg)
	var out []checkResult
	for i, t := range targets {
		out = append(out, checkResult{Category: "cloud", Name: t.Label + ".allowed_sources", Status: statusOK, Detail: lines[i]})
	}
	if confirmed != "" {
		out = append(out, checkResult{Category: "config", Name: "escalation.skip_if_recently_confirmed", Status: statusOK,
			Detail: confirmed + "; reads confirmations from the RAG store (/pending, note, sync, tracker webhook — a Telegram ✅ press is not stored and doesn't count)"})
	}
	return out
}
