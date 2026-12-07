package hastate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Dedup is the shared duplicate-delivery filter (table ha_dedup).
type Dedup struct {
	DB *sql.DB
	// Owner is recorded in claimed_by, for debugging only.
	Owner string
}

// Claim reports whether fp was not claimed within window (and claims it
// now). Of any number of concurrent Claims of the same fingerprint, on
// any number of replicas, exactly one returns true: the row is either
// inserted, or updated only while its claim is older than window, and
// Postgres serializes both on the primary key.
func (d *Dedup) Claim(ctx context.Context, fp string, window time.Duration) (bool, error) {
	var one int
	err := d.DB.QueryRowContext(ctx, `
INSERT INTO ha_dedup (fingerprint, claimed_at, claimed_by) VALUES ($1, now(), $2)
ON CONFLICT (fingerprint) DO UPDATE SET claimed_at = now(), claimed_by = EXCLUDED.claimed_by
 WHERE ha_dedup.claimed_at <= now() - make_interval(secs => $3)
RETURNING 1`, fp, d.Owner, secs(window)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("hastate: dedup claim: %w", err)
	}
	return true, nil
}

// Clear forgets fp (its alert resolved), on every replica at once.
func (d *Dedup) Clear(ctx context.Context, fp string) error {
	if _, err := d.DB.ExecContext(ctx, `DELETE FROM ha_dedup WHERE fingerprint = $1`, fp); err != nil {
		return fmt.Errorf("hastate: dedup clear: %w", err)
	}
	return nil
}

// Prune deletes claims older than window; they no longer suppress
// anything, they only take space.
func (d *Dedup) Prune(ctx context.Context, window time.Duration) (int64, error) {
	r, err := d.DB.ExecContext(ctx, `DELETE FROM ha_dedup WHERE claimed_at <= now() - make_interval(secs => $1)`, secs(window))
	if err != nil {
		return 0, fmt.Errorf("hastate: dedup prune: %w", err)
	}
	return r.RowsAffected()
}

// RateWindow is a shared fixed-window counter (table ha_rate_window),
// used for escalation.max_per_hour.
type RateWindow struct {
	DB   *sql.DB
	Name string // row key, e.g. "escalation"
}

// Allow claims one slot if fewer than max were used in the current
// window, starting a fresh window when the current one is older than
// period — the same fixed-window rule as the in-memory counter. The
// check and the increment are one statement, so concurrent callers on
// different replicas can't overshoot max between them.
func (r *RateWindow) Allow(ctx context.Context, max int, period time.Duration) (bool, error) {
	var used int
	err := r.DB.QueryRowContext(ctx, `
INSERT INTO ha_rate_window AS w (name, window_start, used) VALUES ($1, now(), 1)
ON CONFLICT (name) DO UPDATE SET
    window_start = CASE WHEN w.window_start <= now() - make_interval(secs => $3) THEN now() ELSE w.window_start END,
    used         = CASE WHEN w.window_start <= now() - make_interval(secs => $3) THEN 1 ELSE w.used + 1 END
 WHERE w.window_start <= now() - make_interval(secs => $3) OR w.used < $2
RETURNING used`, r.Name, max, secs(period)).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("hastate: rate window %s: %w", r.Name, err)
	}
	// max <= 0 never reaches here from the gateway (unlimited skips the
	// call), but a fresh row inserts used=1 regardless of max.
	return max > 0 && used <= max, nil
}

// Used returns how many slots the current window has used (0 if the
// window has expired or never started), for tests and diagnostics.
func (r *RateWindow) Used(ctx context.Context, period time.Duration) (int, error) {
	var used int
	err := r.DB.QueryRowContext(ctx, `SELECT used FROM ha_rate_window WHERE name = $1 AND window_start > now() - make_interval(secs => $2)`,
		r.Name, secs(period)).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}
