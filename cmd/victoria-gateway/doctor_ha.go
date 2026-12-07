package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/hastate"
)

// haReport is what the doctor reads about ha.enabled from the database.
type haReport struct {
	Missing  []string
	Leader   hastate.LeaderInfo
	HasLease bool
	Replicas []hastate.Replica
}

// haProbeFunc reads an haReport; tests replace it (doctorEnv.haProbe).
type haProbeFunc func(ctx context.Context, dsn string, lease time.Duration) (haReport, error)

func probeHADatabase(ctx context.Context, dsn string, lease time.Duration) (haReport, error) {
	db, err := hastate.Open(dsn, "victoria-gateway doctor")
	if err != nil {
		return haReport{}, err
	}
	defer func() { _ = db.Close() }()
	var r haReport
	if r.Missing, err = hastate.Missing(ctx, db); err != nil || len(r.Missing) > 0 {
		return r, err
	}
	if r.Leader, r.HasLease, err = hastate.CurrentLeader(ctx, db, haLeaseName); err != nil {
		return r, err
	}
	r.Replicas, err = hastate.LiveReplicas(ctx, db, lease)
	return r, err
}

// haDoctorChecks reports ha.enabled: are the tables there, who is
// leader, which replicas are alive. Read-only.
func haDoctorChecks(cfg *config.Config, opts doctorOptions, env doctorEnv) []checkResult {
	if !cfg.HAEnabled() {
		return nil
	}
	probe := env.haProbe
	if probe == nil {
		probe = probeHADatabase
	}
	lease := time.Duration(cfg.HA.EffectiveLeaseSec()) * time.Second
	// runCheck may give up on a probe at its deadline and leave it
	// running, so the report comes back over a channel, not a shared var.
	done := make(chan haReport, 1)
	out := []checkResult{runCheck("ha", "schema", opts.timeout, func(ctx context.Context) (doctorStatus, string) {
		rep, err := probe(ctx, cfg.RAG.PostgresDSN, lease)
		if err != nil {
			return statusFail, err.Error()
		}
		if len(rep.Missing) > 0 {
			return statusFail, hastate.MissingError(rep.Missing).Error()
		}
		done <- rep
		return statusOK, "shared-state tables present (dedup, max_per_hour, buttons, maintenance windows, leader lease)"
	})}
	var rep haReport
	select {
	case rep = <-done:
	default:
		return out
	}
	leader := checkResult{Category: "ha", Name: "leader"}
	switch {
	case !rep.HasLease:
		leader.Status, leader.Detail = statusWarn, "no replica holds the leader lease (none running, or none can reach the database): Telegram buttons are not being polled"
	case rep.Leader.ExpiresIn <= 0:
		leader.Status, leader.Detail = statusWarn, fmt.Sprintf("lease of %s expired %s ago and nobody took it over", rep.Leader.Holder, (-rep.Leader.ExpiresIn).Round(time.Second))
	default:
		leader.Status, leader.Detail = statusOK, fmt.Sprintf("%s (epoch %d, lease renewed, expires in %s)", rep.Leader.Holder, rep.Leader.Epoch, rep.Leader.ExpiresIn.Round(time.Second))
	}
	ids := make([]string, 0, len(rep.Replicas))
	for _, r := range rep.Replicas {
		ids = append(ids, r.ID)
	}
	replicas := checkResult{Category: "ha", Name: "replicas", Status: statusOK,
		Detail: fmt.Sprintf("%d live: %s", len(ids), strings.Join(ids, ", "))}
	if len(ids) == 0 {
		replicas.Status, replicas.Detail = statusWarn, fmt.Sprintf("no replica heartbeated in the last %s", lease)
	}
	return append(out, leader, replicas)
}
