package rag_test

import (
	"context"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/internal/pgtest"
	"github.com/gordonwei/victoria-gateway/pkg/rag"
)

// LatestConfirmedSince against a real Postgres (the sqlmock tests only
// check the SQL text): exact (alertname, host) match, pending rows don't
// count, the since boundary holds, and the latest confirmation wins.
func TestLatestConfirmedSince_Postgres(t *testing.T) {
	dsn := pgtest.Schema(t)
	s, err := rag.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	emb := make([]float32, 1024)
	emb[0] = 1

	insert := func(alert, host string) int64 {
		id, err := s.InsertPending(ctx, rag.Record{AlertName: alert, Host: host, LogExcerpt: "l", Summary: "s"}, emb)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	start := time.Now().Add(-time.Second)

	pending := insert("LogSourceSilent", "monitor-host")
	_ = pending
	if _, ok, err := s.LatestConfirmedSince(ctx, "LogSourceSilent", "monitor-host", start); err != nil || ok {
		t.Fatalf("pending only: ok=%v err=%v, want not found", ok, err)
	}

	first := insert("LogSourceSilent", "monitor-host")
	if err := s.ConfirmPending(ctx, first, "known flapping, prometheus compaction"); err != nil {
		t.Fatal(err)
	}
	other := insert("LogSourceSilent", "other-host")
	if err := s.ConfirmPending(ctx, other, "x"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	second := insert("LogSourceSilent", "monitor-host")
	if err := s.ConfirmPending(ctx, second, "same again"); err != nil {
		t.Fatal(err)
	}

	rec, ok, err := s.LatestConfirmedSince(ctx, "LogSourceSilent", "monitor-host", start)
	if err != nil || !ok || rec.ID != second || rec.Resolution != "same again" {
		t.Fatalf("got id=%d ok=%v err=%v resolution=%q, want the latest (%d)", rec.ID, ok, err, rec.Resolution, second)
	}
	if _, ok, _ := s.LatestConfirmedSince(ctx, "LogSourceSilent", "monitor-host", time.Now().Add(time.Hour)); ok {
		t.Error("a since in the future must find nothing")
	}
	if _, ok, _ := s.LatestConfirmedSince(ctx, "logsourcesilent", "monitor-host", start); ok {
		t.Error("alertname must match exactly")
	}
	if _, ok, _ := s.LatestConfirmedSince(ctx, "LogSourceSilent", "monitor", start); ok {
		t.Error("host must match exactly, not by prefix")
	}
}
