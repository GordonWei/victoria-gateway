package outbox

import (
	"context"
	"testing"

	"github.com/gordonwei/victoria-gateway/internal/pgtest"
)

// TestPGStore runs against a real database when VG_TEST_POSTGRES_DSN
// points at one (see internal/pgtest, which gives the test its own schema
// with pkg/rag/schema.sql applied), e.g.
//
//	docker run -d --rm -e POSTGRES_PASSWORD=t -p 127.0.0.1:55432:5432 pgvector/pgvector:pg16
//	VG_TEST_POSTGRES_DSN=postgres://postgres:t@127.0.0.1:55432/postgres go test ./pkg/outbox/
//
// Skipped otherwise.
func TestPGStore(t *testing.T) {
	dsn := pgtest.Schema(t)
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

// Without SetOwner, Add must keep working against a database from before
// ha (no owner column); with it, the owner is recorded.
func TestPGStore_Owner(t *testing.T) {
	dsn := pgtest.Schema(t)
	ctx := context.Background()
	s, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	id, err := s.Add(ctx, "fp", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	s.SetOwner("replica-1")
	id2, err := s.Add(ctx, "fp2", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var owner1, owner2 *string
	_ = s.db.QueryRowContext(ctx, `SELECT owner FROM analysis_outbox WHERE id = $1`, id).Scan(&owner1)
	_ = s.db.QueryRowContext(ctx, `SELECT owner FROM analysis_outbox WHERE id = $1`, id2).Scan(&owner2)
	if owner1 != nil || owner2 == nil || *owner2 != "replica-1" {
		t.Fatalf("owners = %v, %v; want NULL and replica-1", owner1, owner2)
	}

	if _, err := s.db.ExecContext(ctx, `ALTER TABLE analysis_outbox DROP COLUMN owner`); err != nil {
		t.Fatal(err)
	}
	s.SetOwner("")
	if _, err := s.Add(ctx, "fp3", []byte(`{}`)); err != nil {
		t.Fatalf("Add without ha against a pre-ha table: %v", err)
	}
}
