package rag

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/internal/pgtest"
)

func TestPGStore_Judgments(t *testing.T) {
	dsn := pgtest.Schema(t)
	ctx := context.Background()
	s, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if has, err := s.HasJudgments(ctx); err != nil || !has {
		t.Fatalf("HasJudgments = %v, %v", has, err)
	}
	since := time.Now().Add(-time.Minute)
	before, err := s.QualityCounts(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	vec := make([]float32, 1024)
	vec[0] = 1
	insert := func() int64 {
		id, err := s.InsertPending(ctx, Record{AlertName: "JudgmentTest", Host: "h"}, vec)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = s.db.Exec(`DELETE FROM incidents WHERE id = $1`, id) })
		return id
	}
	local, escalated, old := insert(), insert(), insert()
	if err := s.RecordAnalysis(ctx, local, false); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAnalysis(ctx, escalated, true); err != nil {
		t.Fatal(err)
	}
	for id, v := range map[int64]string{local: VerdictWrong, escalated: VerdictCorrect, old: VerdictCorrect} {
		if err := s.SetVerdict(ctx, id, v, "tester"); err != nil {
			t.Fatal(err)
		}
	}
	after, err := s.QualityCounts(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	if after.Local.Wrong-before.Local.Wrong != 1 || after.Escalated.Correct-before.Escalated.Correct != 1 || after.Unknown.Correct-before.Unknown.Correct != 1 {
		t.Fatalf("before %+v after %+v", before, after)
	}
	wrong, err := s.WrongAnalyses(ctx, since, 10)
	if err != nil || len(wrong) == 0 {
		t.Fatalf("wrong = %v, %v", wrong, err)
	}
	// A wrong local answer that a person had already escalated by button is
	// not a missed escalation.
	if err := s.RecordButtonEscalation(ctx, local); err != nil {
		t.Fatal(err)
	}
	pressed, err := s.QualityCounts(ctx, since)
	if err != nil || pressed.LocalWrongPressed-before.LocalWrongPressed != 1 || pressed.Local.Wrong != after.Local.Wrong {
		t.Fatalf("after button escalation: %+v, %v", pressed, err)
	}
	// A verdict keeps what was recorded about escalation, and clears cleanly.
	if err := s.SetVerdict(ctx, local, VerdictNone, "tester"); err != nil {
		t.Fatal(err)
	}
	j, err := s.GetJudgment(ctx, local)
	if err != nil || j.Verdict != "" || j.By != "" || !j.At.IsZero() || j.Escalated == nil || *j.Escalated {
		t.Fatalf("cleared judgment = %+v, %v", j, err)
	}
	if err := s.SetVerdict(ctx, -1, VerdictWrong, "tester"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing incident: %v", err)
	}
}
