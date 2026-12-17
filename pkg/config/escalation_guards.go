package config

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gordonwei/victoria-gateway/pkg/glob"
)

// Alert source identifiers, as allowed_sources spells them and as
// cmd/victoria-gateway stamps them on each alert it receives.
const (
	SourceAlertmanager  = "alertmanager"
	SourceGrafana       = "grafana"
	SourceGenericPrefix = "generic:"
	// The built-in hosted-monitoring sources; the same strings as
	// alertsource.Source* (a test in cmd/victoria-gateway keeps them equal;
	// this package can't import alertsource).
	SourceCloudWatch    = "cloudwatch"
	SourceGCPMonitoring = "gcp-monitoring"
	SourceAzureMonitor  = "azure-monitor"
	SourcePagerDuty     = "pagerduty"
	SourcePagerDutyV3   = "pagerduty-v3"
	// SourceA2A is what an A2A triage request is stamped with, so an
	// escalation target's allowed_sources can take or refuse A2A.
	SourceA2A = "a2a"
)

// AlertSourceIDs lists every alert source this config receives alerts
// from: alertmanager always, grafana when alert_sources.grafana is
// enabled, generic:<name> for each alert_sources.generic entry, and each
// enabled built-in source (cloudwatch, gcp-monitoring, azure-monitor,
// pagerduty, pagerduty-v3).
// Sorted, so error messages that quote it are stable. A new webhook
// source adds its identifier here.
func (c *Config) AlertSourceIDs() []string {
	ids := []string{SourceAlertmanager}
	if c.A2AEnabled() {
		ids = append(ids, SourceA2A)
	}
	if a := c.AlertSources; a != nil {
		if a.Grafana != nil && a.Grafana.Enabled {
			ids = append(ids, SourceGrafana)
		}
		for _, g := range a.Generic {
			ids = append(ids, SourceGenericPrefix+g.Name)
		}
		if a.CloudWatch != nil && a.CloudWatch.Enabled {
			ids = append(ids, SourceCloudWatch)
		}
		if a.GCPMonitoring != nil && a.GCPMonitoring.Enabled {
			ids = append(ids, SourceGCPMonitoring)
		}
		if a.AzureMonitor != nil && a.AzureMonitor.Enabled {
			ids = append(ids, SourceAzureMonitor)
		}
		if pd := a.PagerDuty; pd != nil {
			if pd.Enabled {
				ids = append(ids, SourcePagerDuty)
			}
			if pd.WebhooksV3 != nil && pd.WebhooksV3.Enabled {
				ids = append(ids, SourcePagerDutyV3)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

// EscalationTargetBlocks returns every place an escalation target can be
// configured, labeled the way config errors name them: cloud,
// cloud_fallbacks[i], escalation_targets.<name> (sorted by name).
func (c *Config) EscalationTargetBlocks() []LabeledCloud {
	var out []LabeledCloud
	if c.Cloud != nil {
		out = append(out, LabeledCloud{"cloud", c.Cloud})
	}
	for i, fb := range c.CloudFallbacks {
		if fb != nil {
			out = append(out, LabeledCloud{fmt.Sprintf("cloud_fallbacks[%d]", i), fb})
		}
	}
	names := make([]string, 0, len(c.EscalationTargets))
	for n := range c.EscalationTargets {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if t := c.EscalationTargets[n]; t != nil {
			out = append(out, LabeledCloud{"escalation_targets." + n, t})
		}
	}
	return out
}

// LabeledCloud is one escalation target block and its config path.
type LabeledCloud struct {
	Label string
	Cloud *CloudConfig
}

// validateEscalationGuards checks allowed_sources on every escalation
// target and escalation.skip_if_recently_confirmed. Both are optional;
// a config with neither passes untouched.
func (c *Config) validateEscalationGuards() error {
	known := c.AlertSourceIDs()
	isKnown := map[string]bool{}
	for _, id := range known {
		isKnown[id] = true
	}
	quoted := make([]string, len(known))
	for i, id := range known {
		quoted[i] = fmt.Sprintf("%q", id)
	}
	for _, t := range c.EscalationTargetBlocks() {
		as := t.Cloud.AllowedSources
		if as == nil {
			continue
		}
		label := t.Label + ".allowed_sources"
		if len(as) == 0 {
			return fmt.Errorf("%s is set but empty, so no alert could ever escalate to it — list the sources that may, or remove allowed_sources to allow every source", label)
		}
		seen := map[string]bool{}
		for _, src := range as {
			if seen[src] {
				return fmt.Errorf("%s lists %q more than once", label, src)
			}
			seen[src] = true
			if isKnown[src] {
				continue
			}
			switch {
			case src == SourceGrafana:
				return fmt.Errorf("%s: %q is not enabled — set alert_sources.grafana.enabled: true, or remove it from the list", label, src)
			case strings.HasPrefix(src, SourceGenericPrefix):
				return fmt.Errorf("%s: %q is not defined — there is no alert_sources.generic entry named %q", label, src, strings.TrimPrefix(src, SourceGenericPrefix))
			case strings.HasPrefix(src, "generic/"):
				return fmt.Errorf("%s: %q is not a source name — generic sources are written %q", label, src, SourceGenericPrefix+strings.TrimPrefix(src, "generic/"))
			}
			return fmt.Errorf("%s: unknown alert source %q (this config receives alerts from %s)", label, src, strings.Join(quoted, ", "))
		}
	}

	s := c.Escalation.SkipIfRecentlyConfirmed
	if s == nil {
		return nil
	}
	const label = "escalation.skip_if_recently_confirmed"
	if s.WithinHours < 0 {
		return fmt.Errorf("%s.within_hours must be >= 0 (0 turns it off)", label)
	}
	if s.WithinHours == 0 {
		if len(s.Bypass) > 0 {
			return fmt.Errorf("%s.bypass is set but within_hours is 0, so the rule is off and bypass does nothing — set within_hours or remove the block", label)
		}
		return nil
	}
	if c.RAG == nil || !c.RAG.Enabled {
		return fmt.Errorf("%s is set but rag.enabled is not — confirmed incidents live in the RAG Postgres database, so without it there is nothing to check and the rule would never apply", label)
	}
	if c.CloudOnly() {
		return fmt.Errorf("%s is set but no summarizer is configured (cloud-only) — skipping the cloud would leave the alert with no analysis at all", label)
	}
	if c.Cloud == nil && len(c.EscalationTargets) == 0 {
		return fmt.Errorf("%s is set but cloud is not configured in config.yaml — nothing escalates, so there is nothing to skip", label)
	}
	for i, m := range s.Bypass {
		if len(m) == 0 {
			return fmt.Errorf("%s.bypass[%d] is empty — an empty matcher set would match every alert and turn the rule off", label, i)
		}
		if err := glob.ValidateMatchers(m); err != nil {
			return fmt.Errorf("%s.bypass[%d]: %w", label, i, err)
		}
	}
	return nil
}
