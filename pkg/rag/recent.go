package rag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// RecentConfirmer answers "did a person confirm an incident with exactly
// this (alertname, host) since a given time". It is separate from Store
// so the many test fakes of Store don't all need it; PGStore implements
// it, and callers type-assert. Used by
// escalation.skip_if_recently_confirmed.
//
// What it can't answer: whether that confirmation said "known noise" or
// "real problem, fixed". The incidents table stores a free-text
// resolution and a status, nothing more (see schema.sql).
type RecentConfirmer interface {
	// LatestConfirmedSince returns the most recently confirmed record
	// whose alert_name and host equal alertName and host exactly and
	// whose confirmed_at is at or after since. ok is false when there is
	// none.
	LatestConfirmedSince(ctx context.Context, alertName, host string, since time.Time) (rec Record, ok bool, err error)
}

// LatestConfirmedSince implements RecentConfirmer. Duplicates confirmed
// as part of a group (dup_of set) count too: they were confirmed by the
// same person at the same time as their representative.
func (s *PGStore) LatestConfirmedSince(ctx context.Context, alertName, host string, since time.Time) (Record, bool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+recordColumns+`
		FROM incidents
		WHERE status = 'confirmed' AND alert_name = $1 AND host = $2 AND confirmed_at >= $3
		ORDER BY confirmed_at DESC, id DESC
		LIMIT 1
	`, alertName, host, since)
	r, err := scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("rag latest confirmed: %w", err)
	}
	return r, true, nil
}

var _ RecentConfirmer = (*PGStore)(nil)
