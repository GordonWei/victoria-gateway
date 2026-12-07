package config

import "fmt"

// HA defaults and bounds.
const (
	DefaultHALeaseSec   = 15
	MinHALeaseSec       = 3
	MaxHALeaseSec       = 300
	DefaultHARefreshSec = 5
)

// HAConfig lets more than one replica run against the same database
// (ha: {enabled: true}). The state that used to live only in process
// memory — the duplicate-delivery filter, escalation.max_per_hour,
// Telegram buttons, runtime maintenance window changes — moves into the
// RAG Postgres database, and a lease row picks one leader replica for
// the work only one may do (Telegram long polling, re-running a dead
// replica's unfinished analyses). See pkg/hastate.
//
// Nil or Enabled false: everything stays in memory, exactly as before,
// with no extra database calls — and the deployment must stay at one
// replica.
type HAConfig struct {
	Enabled bool `yaml:"enabled"`
	// LeaseSec is how long the leader's lease lasts without a renewal:
	// the longest a crashed or partitioned leader's work (Telegram
	// polling, mainly) can go unattended before another replica takes
	// over. It is also how long a replica can miss heartbeats before its
	// unfinished analyses are re-run elsewhere. 0 means 15; 3 to 300.
	LeaseSec int `yaml:"lease_sec"`
	// RefreshSec is how often each replica re-reads the shared
	// maintenance windows, i.e. how long a PUT /maintenance-windows on
	// one replica can take to apply on the others. 0 means 5.
	RefreshSec int `yaml:"refresh_sec"`
}

// HAEnabled reports whether the ha block is present and switched on.
func (c *Config) HAEnabled() bool { return c.HA != nil && c.HA.Enabled }

// EffectiveLeaseSec returns LeaseSec with its default applied.
func (h *HAConfig) EffectiveLeaseSec() int {
	if h == nil || h.LeaseSec == 0 {
		return DefaultHALeaseSec
	}
	return h.LeaseSec
}

// EffectiveRefreshSec returns RefreshSec with its default applied.
func (h *HAConfig) EffectiveRefreshSec() int {
	if h == nil || h.RefreshSec == 0 {
		return DefaultHARefreshSec
	}
	return h.RefreshSec
}

func (c *Config) validateHA() error {
	if c.HA == nil {
		return nil
	}
	h := c.HA
	if h.LeaseSec != 0 && (h.LeaseSec < MinHALeaseSec || h.LeaseSec > MaxHALeaseSec) {
		return fmt.Errorf("ha.lease_sec must be between %d and %d (0 means the %ds default)", MinHALeaseSec, MaxHALeaseSec, DefaultHALeaseSec)
	}
	if h.RefreshSec < 0 || h.RefreshSec > 300 {
		return fmt.Errorf("ha.refresh_sec must be between 1 and 300 (0 means the %ds default)", DefaultHARefreshSec)
	}
	if !h.Enabled {
		return nil
	}
	if c.RAG == nil || !c.RAG.Enabled || c.RAG.PostgresDSN == "" {
		return fmt.Errorf("ha.enabled is true but rag.enabled/rag.postgres_dsn is not set — the shared state lives in the RAG Postgres database, so RAG must be enabled too")
	}
	return nil
}
