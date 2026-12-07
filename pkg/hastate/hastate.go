// Package hastate keeps the state victoria-gateway needs to share between
// replicas in Postgres, for ha.enabled: true. Without that setting none of
// this is used: the gateway keeps every piece of it in process memory, as
// it always has, and makes no extra database calls.
//
// What moves here, and why each one has to:
//
//   - Dedup: the 10-minute duplicate-delivery filter. Alertmanager's
//     retry of the same alert can land on a different replica than the
//     first delivery; a per-process map would analyze, file and notify
//     twice.
//   - RateWindow: escalation.max_per_hour. Per-process counters would let
//     N replicas spend N times the budget.
//   - Buttons: Telegram button nonces. A button is issued by whichever
//     replica sent the notification, but presses are read by the one
//     replica that polls getUpdates (the leader).
//   - Windows: maintenance windows changed with PUT /maintenance-windows
//     on one replica must apply on all of them.
//   - Elector and Replicas: a lease row picks the one replica that runs
//     leader-only work (Telegram long polling, re-running unfinished
//     analyses of dead replicas, cleanup), and heartbeats tell which
//     replicas are alive.
//
// Every write that decides "who gets to do this" is a single atomic
// statement (INSERT ... ON CONFLICT ... WHERE ... RETURNING, or UPDATE
// ... RETURNING), so two replicas racing on the same alert or the same
// button can't both win. Times are compared on the database clock
// (now()), never the replicas' own clocks.
//
// The tables are in pkg/rag/schema.sql next to RAG's, and are created by
// re-running that file (everything in it is IF NOT EXISTS).
package hastate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// tables are what ha.enabled needs; Missing reports any that aren't there.
var tables = []string{"ha_replicas", "ha_leader", "ha_dedup", "ha_rate_window", "ha_buttons", "ha_maintenance_windows", "analysis_outbox"}

// Open opens a connection pool against dsn (rag.postgres_dsn), tagging
// every connection with application_name so an operator can tell the
// gateway's sessions apart in pg_stat_activity. Callers Close it.
func Open(dsn, appName string) (*sql.DB, error) {
	cfg, err := pgxConfig(dsn, appName)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("hastate: ping postgres: %w", err)
	}
	return db, nil
}

// Missing returns the HA tables (and the analysis_outbox.owner column)
// that don't exist yet, so startup can refuse with a clear "re-run
// schema.sql" instead of failing on the first alert.
func Missing(ctx context.Context, db *sql.DB) ([]string, error) {
	var missing []string
	for _, t := range tables {
		var ok bool
		if err := db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, t).Scan(&ok); err != nil {
			return nil, fmt.Errorf("hastate: probe %s: %w", t, err)
		}
		if !ok {
			missing = append(missing, t)
		}
	}
	var hasOwner bool
	// The column of whichever analysis_outbox the search_path resolves
	// to — the same table the gateway's queries will hit.
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_attribute
		WHERE attrelid = to_regclass('analysis_outbox') AND attname = 'owner' AND NOT attisdropped)`).Scan(&hasOwner); err != nil {
		return nil, fmt.Errorf("hastate: probe analysis_outbox.owner: %w", err)
	}
	if !hasOwner {
		missing = append(missing, "analysis_outbox.owner")
	}
	return missing, nil
}

// MissingError formats Missing's result for a startup failure.
func MissingError(missing []string) error {
	return fmt.Errorf("ha.enabled is true but the database is missing %s — re-run pkg/rag/schema.sql against rag.postgres_dsn (it is safe to re-run) and start again",
		strings.Join(missing, ", "))
}

// secs renders d for make_interval(secs => ...).
func secs(d time.Duration) float64 { return d.Seconds() }

func pgxConfig(dsn, appName string) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("hastate: parse postgres_dsn: %w", err)
	}
	if appName != "" {
		if cfg.RuntimeParams == nil {
			cfg.RuntimeParams = map[string]string{}
		}
		cfg.RuntimeParams["application_name"] = appName
	}
	// A dial to an unreachable database must not outlast a lease
	// renewal; the elector's own deadlines also bound it.
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 5 * time.Second
	}
	return cfg, nil
}
