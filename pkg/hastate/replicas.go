package hastate

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"
)

// Heartbeat keeps this replica's row in ha_replicas fresh. A replica
// whose heartbeat is older than the lease is treated as dead: its
// unfinished analyses (analysis_outbox rows it owns) are re-run by the
// leader.
//
// It is separate from the Elector on purpose: on shutdown the lease is
// released at once (so another replica takes over Telegram polling
// without waiting), but the heartbeat keeps going until the in-flight
// analyses have drained — otherwise the leader would re-run analyses
// this replica is still finishing.
type Heartbeat struct {
	DB       *sql.DB
	ID       string
	Interval time.Duration
}

// Beat records one heartbeat.
func (h *Heartbeat) Beat(ctx context.Context) error {
	_, err := h.DB.ExecContext(ctx, `
INSERT INTO ha_replicas (replica_id, started_at, heartbeat_at) VALUES ($1, now(), now())
ON CONFLICT (replica_id) DO UPDATE SET heartbeat_at = now()`, h.ID)
	if err != nil {
		return fmt.Errorf("hastate: heartbeat: %w", err)
	}
	return nil
}

// Run beats every Interval until ctx ends, then deletes the row: a
// replica that stopped cleanly has nothing left for anyone to re-run.
func (h *Heartbeat) Run(ctx context.Context) {
	t := time.NewTicker(h.Interval)
	defer t.Stop()
	for {
		bctx, cancel := context.WithTimeout(ctx, h.Interval)
		if err := h.Beat(bctx); err != nil && ctx.Err() == nil {
			log.Printf("ha: %v", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if _, err := h.DB.ExecContext(dctx, `DELETE FROM ha_replicas WHERE replica_id = $1`, h.ID); err != nil {
				log.Printf("ha: remove replica row: %v", err)
			}
			cancel()
			return
		case <-t.C:
		}
	}
}

// Replica is one row of ha_replicas.
type Replica struct {
	ID       string
	Started  time.Time
	LastSeen time.Duration // how long ago its last heartbeat was
}

// LiveReplicas lists replicas that heartbeated within within.
func LiveReplicas(ctx context.Context, db *sql.DB, within time.Duration) ([]Replica, error) {
	rows, err := db.QueryContext(ctx, `
SELECT replica_id, started_at, EXTRACT(EPOCH FROM (now() - heartbeat_at)) * 1000
  FROM ha_replicas WHERE heartbeat_at > now() - make_interval(secs => $1) ORDER BY started_at`, secs(within))
	if err != nil {
		return nil, fmt.Errorf("hastate: list replicas: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Replica
	for rows.Next() {
		var r Replica
		var ms float64
		if err := rows.Scan(&r.ID, &r.Started, &ms); err != nil {
			return nil, err
		}
		r.LastSeen = time.Duration(ms * float64(time.Millisecond))
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneReplicas deletes rows of replicas gone for longer than olderThan
// (and owning no outbox rows any more), so the table doesn't collect one
// row per pod ever started.
func PruneReplicas(ctx context.Context, db *sql.DB, olderThan time.Duration) (int64, error) {
	r, err := db.ExecContext(ctx, `
DELETE FROM ha_replicas r WHERE heartbeat_at <= now() - make_interval(secs => $1)
   AND NOT EXISTS (SELECT 1 FROM analysis_outbox o WHERE o.owner = r.replica_id)`, secs(olderThan))
	if err != nil {
		return 0, fmt.Errorf("hastate: prune replicas: %w", err)
	}
	return r.RowsAffected()
}
