package outbox

import (
	"context"
	"os"
	"testing"
)

// TestPGStore runs against a real database when VG_TEST_POSTGRES_DSN
// points at one with pkg/rag/schema.sql applied, e.g.
//
//	docker run -d --rm -e POSTGRES_PASSWORD=t -p 127.0.0.1:55432:5432 \
//	  -v $PWD/pkg/rag/schema.sql:/docker-entrypoint-initdb.d/01.sql:ro pgvector/pgvector:pg16
//	VG_TEST_POSTGRES_DSN=postgres://postgres:t@127.0.0.1:55432/postgres go test ./pkg/outbox/
//
// Skipped otherwise.
func TestPGStore(t *testing.T) {
	dsn := os.Getenv("VG_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("VG_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	s, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	if ok, err := s.HasTable(ctx); err != nil || !ok {
		t.Fatalf("HasTable = %v, %v; want true (apply pkg/rag/schema.sql first)", ok, err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM analysis_outbox`); err != nil {
		t.Fatal(err)
	}

	a, err := s.Add(ctx, "fp-a", []byte(`{"labels":{"alertname":"A"}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Add(ctx, "fp-b", []byte(`{"labels":{"alertname":"中文"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Bump(ctx, b); err != nil {
		t.Fatal(err)
	}
	items, err := s.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != a || items[1].ID != b {
		t.Fatalf("Pending = %+v, want [%d %d] oldest first", items, a, b)
	}
	if items[1].Attempts != 1 || items[1].Fingerprint != "fp-b" || string(items[1].Alert) != `{"labels":{"alertname":"中文"}}` {
		t.Errorf("item b = %+v", items[1])
	}
	if items[0].ReceivedAt.IsZero() {
		t.Error("received_at not set")
	}
	if err := s.Done(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.Done(ctx, a); err != nil {
		t.Errorf("second Done of the same id: %v, want nil", err)
	}
	items, _ = s.Pending(ctx)
	if len(items) != 1 || items[0].ID != b {
		t.Errorf("after Done: %+v, want only %d", items, b)
	}
}
