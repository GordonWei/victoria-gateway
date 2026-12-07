package metrics

import (
	"fmt"
	"io"
	"sync/atomic"
)

// haMetrics are only rendered once SetHAEnabled is called (ha.enabled),
// so a single-replica gateway's /metrics output is unchanged.
type haMetrics struct {
	enabled       atomic.Bool
	leader        atomic.Bool
	leaderChanges atomic.Int64
	// fallbacks counts shared-state operations that failed and fell
	// back to this replica's in-memory state, by op (dedup, escalation,
	// maintenance_windows).
	fallbacks labeledCounter
}

// SetHAEnabled turns on the victoria_gateway_ha_* series.
func (c *Counters) SetHAEnabled() {
	if c == nil {
		return
	}
	c.ha.enabled.Store(true)
}

// SetHALeader records whether this replica holds the leader lease.
func (c *Counters) SetHALeader(leader bool) {
	if c == nil {
		return
	}
	if c.ha.leader.Swap(leader) != leader {
		c.ha.leaderChanges.Add(1)
	}
}

// IncHAFallback counts one shared-state operation that failed and used
// this replica's in-memory state instead.
func (c *Counters) IncHAFallback(op string) {
	if c == nil {
		return
	}
	c.ha.fallbacks.inc(op)
}

func (c *Counters) writeHA(w io.Writer) {
	if c == nil || !c.ha.enabled.Load() {
		return
	}
	leader := 0
	if c.ha.leader.Load() {
		leader = 1
	}
	_, _ = fmt.Fprintf(w, "# HELP victoria_gateway_ha_leader 1 while this replica holds the ha leader lease (Telegram polling, outbox re-runs), 0 otherwise.\n# TYPE victoria_gateway_ha_leader gauge\nvictoria_gateway_ha_leader %d\n", leader)
	_, _ = fmt.Fprintf(w, "# HELP victoria_gateway_ha_leader_changes_total Times this replica gained or lost the leader lease.\n# TYPE victoria_gateway_ha_leader_changes_total counter\nvictoria_gateway_ha_leader_changes_total %d\n", c.ha.leaderChanges.Load())
	const name = "victoria_gateway_ha_state_fallback_total"
	_, _ = fmt.Fprintf(w, "# HELP %s Shared-state operations that failed (database unreachable) and fell back to this replica's in-memory state, by op.\n# TYPE %s counter\n", name, name)
	labels, vals := c.ha.fallbacks.snapshot()
	if len(labels) == 0 {
		_, _ = fmt.Fprintf(w, "%s 0\n", name)
	}
	for _, l := range labels {
		_, _ = fmt.Fprintf(w, "%s{op=\"%s\"} %d\n", name, escapeLabelValue(l), vals[l])
	}
}
