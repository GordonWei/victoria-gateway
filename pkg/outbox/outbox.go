// Package outbox keeps webhook_async analyses that were accepted but not
// yet finished in Postgres, so a restart doesn't lose them.
//
// In async mode the webhook answers 202 before the analysis runs. If the
// process is stopped while an analysis is still running and
// shutdown_grace_sec runs out, that alert used to be gone: Alertmanager
// had its 202 and won't resend until repeat_interval, and nothing in the
// process remembered it. With the outbox, each accepted alert is written
// here before the 202 goes out and deleted when its analysis finishes;
// whatever is still here at the next start was cut short and is run
// again.
//
// The table lives in the RAG database (pkg/rag/schema.sql; an existing
// database gets it by re-running that file), the same way pkg/audit's
// does. Writes are
// best-effort: if Postgres is unreachable the alert is still analyzed,
// it just isn't protected against a restart.
package outbox

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
)

// Item is one unfinished analysis.
type Item struct {
	ID          int64
	Fingerprint string
	Alert       []byte // the aiops.Alert as JSON
	ReceivedAt  time.Time
	Attempts    int // how many times a start has already re-run it
}

// Store is what the handler talks to; PGStore in production, MemStore in
// tests.
type Store interface {
	// Add records an accepted alert and returns its id.
	Add(ctx context.Context, fingerprint string, alert []byte) (int64, error)
	// Done removes a finished analysis. Removing an id that isn't there
	// is not an error.
	Done(ctx context.Context, id int64) error
	// Pending returns every unfinished analysis, oldest first.
	Pending(ctx context.Context) ([]Item, error)
	// Bump counts one more re-run attempt for id.
	Bump(ctx context.Context, id int64) error
}

// PGStore is the Postgres-backed Store, writing to analysis_outbox.
type PGStore struct {
	db *sql.DB
	// owner is this replica's id with ha.enabled (see SetOwner), "" without.
	owner string
}

// SetOwner makes Add record which replica accepted each alert (the
// analysis_outbox.owner column, added for ha.enabled). Without it, Add
// writes exactly what it always has. Call before serving.
func (s *PGStore) SetOwner(owner string) { s.owner = owner }

// ClaimOrphans takes over, for owner, every unfinished analysis whose
// owner is not a live replica — no heartbeat in ha_replicas within
// liveWithin — or that has no owner at all (written without ha.enabled).
// Rows of live replicas are left alone: those analyses are still running
// somewhere. Each claimed row counts one more attempt; Attempts in the
// result is the count before this claim, as Pending would have returned
// it. FOR UPDATE SKIP LOCKED keeps two concurrent claimers from taking
// the same row.
func (s *PGStore) ClaimOrphans(ctx context.Context, owner string, liveWithin time.Duration) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx, `
UPDATE analysis_outbox o SET owner = $1, attempts = o.attempts + 1
 WHERE o.id IN (
    SELECT c.id FROM analysis_outbox c
     WHERE c.owner IS NULL
        OR (c.owner <> $1 AND NOT EXISTS (
            SELECT 1 FROM ha_replicas r
             WHERE r.replica_id = c.owner AND r.heartbeat_at > now() - make_interval(secs => $2)))
     ORDER BY c.id
       FOR UPDATE SKIP LOCKED)
RETURNING o.id, o.fingerprint, o.alert, o.received_at, o.attempts - 1`, owner, liveWithin.Seconds())
	if err != nil {
		return nil, fmt.Errorf("outbox: claim orphans: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Item
	for rows.Next() {
		var it Item
		var alert string
		if err := rows.Scan(&it.ID, &it.Fingerprint, &alert, &it.ReceivedAt, &it.Attempts); err != nil {
			return nil, fmt.Errorf("outbox: scan: %w", err)
		}
		it.Alert = []byte(alert)
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// OpenPostgres opens a pool against dsn: the same rag.postgres_dsn RAG
// uses. Callers should Close it on shutdown.
func OpenPostgres(dsn string) (*PGStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("outbox: open postgres: %w", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("outbox: ping postgres: %w", err)
	}
	return &PGStore{db: db}, nil
}

func (s *PGStore) Close() error { return s.db.Close() }

// HasTable reports whether analysis_outbox exists, so a binary upgraded
// without running the migration can say so at startup instead of
// failing on the first alert.
func (s *PGStore) HasTable(ctx context.Context) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT to_regclass('analysis_outbox') IS NOT NULL`).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("outbox: probe table: %w", err)
	}
	return ok, nil
}

func (s *PGStore) Add(ctx context.Context, fingerprint string, alert []byte) (int64, error) {
	var id int64
	var err error
	if s.owner == "" {
		err = s.db.QueryRowContext(ctx,
			`INSERT INTO analysis_outbox (fingerprint, alert) VALUES ($1, $2) RETURNING id`,
			fingerprint, string(alert)).Scan(&id)
	} else {
		err = s.db.QueryRowContext(ctx,
			`INSERT INTO analysis_outbox (fingerprint, alert, owner) VALUES ($1, $2, $3) RETURNING id`,
			fingerprint, string(alert), s.owner).Scan(&id)
	}
	if err != nil {
		return 0, fmt.Errorf("outbox: insert: %w", err)
	}
	return id, nil
}

func (s *PGStore) Done(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM analysis_outbox WHERE id = $1`, id); err != nil {
		return fmt.Errorf("outbox: delete %d: %w", id, err)
	}
	return nil
}

func (s *PGStore) Pending(ctx context.Context) ([]Item, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, fingerprint, alert, received_at, attempts FROM analysis_outbox ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("outbox: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Item
	for rows.Next() {
		var it Item
		var alert string
		if err := rows.Scan(&it.ID, &it.Fingerprint, &alert, &it.ReceivedAt, &it.Attempts); err != nil {
			return nil, fmt.Errorf("outbox: scan: %w", err)
		}
		it.Alert = []byte(alert)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *PGStore) Bump(ctx context.Context, id int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE analysis_outbox SET attempts = attempts + 1 WHERE id = $1`, id); err != nil {
		return fmt.Errorf("outbox: bump %d: %w", id, err)
	}
	return nil
}

// MemStore is an in-memory Store for tests. The zero value is ready.
type MemStore struct {
	mu     sync.Mutex
	nextID int64
	items  []Item
	// Now overrides the clock for ReceivedAt; nil means time.Now.
	Now func() time.Time
	// FailAdd makes Add return an error, to test the best-effort path.
	FailAdd bool
}

func (m *MemStore) Add(ctx context.Context, fingerprint string, alert []byte) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailAdd {
		return 0, fmt.Errorf("outbox: insert: simulated failure")
	}
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	m.nextID++
	m.items = append(m.items, Item{ID: m.nextID, Fingerprint: fingerprint, Alert: append([]byte(nil), alert...), ReceivedAt: now()})
	return m.nextID, nil
}

func (m *MemStore) Done(ctx context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, it := range m.items {
		if it.ID == id {
			m.items = append(m.items[:i], m.items[i+1:]...)
			return nil
		}
	}
	return nil
}

func (m *MemStore) Pending(ctx context.Context) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Item(nil), m.items...), nil
}

func (m *MemStore) Bump(ctx context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		if m.items[i].ID == id {
			m.items[i].Attempts++
		}
	}
	return nil
}
