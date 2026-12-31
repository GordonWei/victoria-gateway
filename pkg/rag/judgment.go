package rag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Verdicts a person can give an analysis. VerdictNone clears one.
const (
	VerdictNone    = ""
	VerdictCorrect = "correct"
	VerdictWrong   = "wrong"
)

// Judgment is what is known about one incident's analysis quality.
// Escalated is nil when the incident was captured before that was
// recorded.
type Judgment struct {
	Escalated *bool
	Verdict   string
	By        string
	At        time.Time
}

// Tally counts analyses by verdict.
type Tally struct {
	Correct   int
	Wrong     int
	Unlabeled int
}

// Labeled is how many of them a person has judged.
func (t Tally) Labeled() int { return t.Correct + t.Wrong }

// Total is every analysis in the tally.
func (t Tally) Total() int { return t.Labeled() + t.Unlabeled }

// QualityCounts splits the tally by whether the analysis was escalated.
// A missed escalation is Local.Wrong: the gateway kept the local answer
// and a person says it was wrong.
type QualityCounts struct {
	Local     Tally
	Escalated Tally
	Unknown   Tally
	// LocalWrongPressed is the part of Local.Wrong that a person had already
	// sent to the cloud with "escalate now": not a missed escalation.
	LocalWrongPressed int
}

// All is the three groups added together.
func (q QualityCounts) All() Tally {
	return Tally{
		Correct:   q.Local.Correct + q.Escalated.Correct + q.Unknown.Correct,
		Wrong:     q.Local.Wrong + q.Escalated.Wrong + q.Unknown.Wrong,
		Unlabeled: q.Local.Unlabeled + q.Escalated.Unlabeled + q.Unknown.Unlabeled,
	}
}

// WrongAnalysis is one analysis a person marked wrong.
type WrongAnalysis struct {
	ID        int64
	AlertName string
	Host      string
	Status    string
	Escalated *bool
	CreatedAt time.Time
}

// HasJudgments reports whether schema.sql has created incident_judgments.
func (s *PGStore) HasJudgments(ctx context.Context) (bool, error) {
	var has bool
	err := s.db.QueryRowContext(ctx, `SELECT to_regclass('incident_judgments') IS NOT NULL`).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("rag check incident_judgments: %w", err)
	}
	return has, nil
}

// RecordAnalysis stores whether a freshly captured incident was escalated.
func (s *PGStore) RecordAnalysis(ctx context.Context, id int64, escalated bool) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO incident_judgments (incident_id, escalated) VALUES ($1, $2)
		ON CONFLICT (incident_id) DO UPDATE SET escalated = EXCLUDED.escalated`, id, escalated)
	if err != nil {
		return fmt.Errorf("rag record analysis: %w", err)
	}
	return nil
}

// RecordButtonEscalation notes that a person sent the incident to the cloud
// with the "escalate now" button.
func (s *PGStore) RecordButtonEscalation(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO incident_judgments (incident_id, escalated_by_button)
		SELECT id, true FROM incidents WHERE id = $1
		ON CONFLICT (incident_id) DO UPDATE SET escalated_by_button = true`, id)
	if err != nil {
		return fmt.Errorf("rag record button escalation: %w", err)
	}
	return nil
}

// SetVerdict records (or, with VerdictNone, clears) a person's verdict.
// It returns ErrNotFound when there is no such incident.
func (s *PGStore) SetVerdict(ctx context.Context, id int64, verdict, by string) error {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO incident_judgments (incident_id, verdict, verdict_by, verdict_at)
		SELECT id, $2::text, CASE WHEN $2::text = '' THEN '' ELSE $3::text END,
		       CASE WHEN $2::text = '' THEN NULL ELSE now() END
		  FROM incidents WHERE id = $1
		ON CONFLICT (incident_id) DO UPDATE
		   SET verdict = EXCLUDED.verdict, verdict_by = EXCLUDED.verdict_by, verdict_at = EXCLUDED.verdict_at`,
		id, verdict, by)
	if err != nil {
		return fmt.Errorf("rag set verdict: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rag set verdict: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetJudgment returns what is recorded for one incident; the zero
// Judgment when nothing is.
func (s *PGStore) GetJudgment(ctx context.Context, id int64) (Judgment, error) {
	var (
		j         Judgment
		escalated sql.NullBool
		at        sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT escalated, verdict, verdict_by, verdict_at FROM incident_judgments WHERE incident_id = $1`, id).
		Scan(&escalated, &j.Verdict, &j.By, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return Judgment{}, nil
	}
	if err != nil {
		return Judgment{}, fmt.Errorf("rag get judgment: %w", err)
	}
	if escalated.Valid {
		j.Escalated = &escalated.Bool
	}
	j.At = at.Time
	return j, nil
}

// QualityCounts tallies incidents captured at or after since (the zero
// time for all of them).
func (s *PGStore) QualityCounts(ctx context.Context, since time.Time) (QualityCounts, error) {
	var q QualityCounts
	rows, err := s.db.QueryContext(ctx, `
		SELECT j.escalated, COALESCE(j.verdict, ''), COALESCE(j.escalated_by_button, false), count(*)
		  FROM incidents i LEFT JOIN incident_judgments j ON j.incident_id = i.id
		 WHERE i.created_at >= $1
		 GROUP BY 1, 2, 3`, since)
	if err != nil {
		return q, fmt.Errorf("rag quality counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			escalated sql.NullBool
			verdict   string
			pressed   bool
			n         int
		)
		if err := rows.Scan(&escalated, &verdict, &pressed, &n); err != nil {
			return q, fmt.Errorf("rag quality counts: %w", err)
		}
		t := &q.Unknown
		if escalated.Valid && escalated.Bool {
			t = &q.Escalated
		} else if escalated.Valid {
			t = &q.Local
		}
		switch verdict {
		case VerdictCorrect:
			t.Correct += n
		case VerdictWrong:
			t.Wrong += n
			if pressed && t == &q.Local {
				q.LocalWrongPressed += n
			}
		default:
			t.Unlabeled += n
		}
	}
	return q, rows.Err()
}

// WrongAnalyses lists incidents marked wrong, newest first.
func (s *PGStore) WrongAnalyses(ctx context.Context, since time.Time, limit int) ([]WrongAnalysis, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.id, i.alert_name, i.host, i.status, j.escalated, i.created_at
		  FROM incidents i JOIN incident_judgments j ON j.incident_id = i.id
		 WHERE j.verdict = 'wrong' AND i.created_at >= $1
		 ORDER BY i.created_at DESC LIMIT $2`, since, limit)
	if err != nil {
		return nil, fmt.Errorf("rag wrong analyses: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []WrongAnalysis
	for rows.Next() {
		var (
			w         WrongAnalysis
			escalated sql.NullBool
		)
		if err := rows.Scan(&w.ID, &w.AlertName, &w.Host, &w.Status, &escalated, &w.CreatedAt); err != nil {
			return nil, fmt.Errorf("rag wrong analyses: %w", err)
		}
		if escalated.Valid {
			w.Escalated = &escalated.Bool
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
