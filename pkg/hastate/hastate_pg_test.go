package hastate

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/internal/pgtest"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/outbox"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// These run against a real Postgres when VG_TEST_POSTGRES_DSN is set (see
// internal/pgtest), and are skipped otherwise.

// twoPools opens two independent pools — two "replicas" — on one schema.
func twoPools(t *testing.T) (dsn string, a, b *sql.DB) {
	t.Helper()
	dsn = pgtest.Schema(t)
	var err error
	if a, err = Open(dsn, "test-a"); err != nil {
		t.Fatal(err)
	}
	if b, err = Open(dsn, "test-b"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	return dsn, a, b
}

func TestMissing(t *testing.T) {
	_, db, _ := twoPools(t)
	missing, err := Missing(context.Background(), db)
	if err != nil || len(missing) != 0 {
		t.Fatalf("Missing = %v, %v; want none after schema.sql", missing, err)
	}
	if _, err := db.Exec(`DROP TABLE ha_buttons; ALTER TABLE analysis_outbox DROP COLUMN owner`); err != nil {
		t.Fatal(err)
	}
	missing, _ = Missing(context.Background(), db)
	if len(missing) != 2 || missing[0] != "ha_buttons" || missing[1] != "analysis_outbox.owner" {
		t.Fatalf("Missing = %v", missing)
	}
}

func TestDedup_ExactlyOneClaimAcrossReplicas(t *testing.T) {
	_, a, b := twoPools(t)
	ctx := context.Background()
	reps := []*Dedup{{DB: a, Owner: "a"}, {DB: b, Owner: "b"}}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(d *Dedup) {
			defer wg.Done()
			ok, err := d.Claim(ctx, "fp-1", 10*time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		}(reps[i%2])
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d claims won, want exactly 1", wins.Load())
	}
	// Clear on one replica frees it for the other.
	if err := reps[0].Clear(ctx, "fp-1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := reps[1].Claim(ctx, "fp-1", 10*time.Minute); !ok {
		t.Fatal("claim after Clear refused")
	}
	// An expired claim can be taken again.
	if ok, _ := reps[0].Claim(ctx, "fp-2", 10*time.Minute); !ok {
		t.Fatal("first claim refused")
	}
	time.Sleep(1100 * time.Millisecond)
	if ok, _ := reps[1].Claim(ctx, "fp-2", time.Second); !ok {
		t.Fatal("claim of an expired fingerprint refused")
	}
	if n, err := reps[0].Prune(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("Prune(1h) = %d, %v", n, err)
	}
	if n, err := reps[0].Prune(ctx, 0); err != nil || n != 2 {
		t.Fatalf("Prune(0) = %d, %v; want 2", n, err)
	}
}

func TestRateWindow_SharedBudget(t *testing.T) {
	_, a, b := twoPools(t)
	ctx := context.Background()
	reps := []*RateWindow{{DB: a, Name: "escalation"}, {DB: b, Name: "escalation"}}
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(r *RateWindow) {
			defer wg.Done()
			ok, err := r.Allow(ctx, 3, time.Hour)
			if err != nil {
				t.Error(err)
			}
			if ok {
				allowed.Add(1)
			}
		}(reps[i%2])
	}
	wg.Wait()
	if allowed.Load() != 3 {
		t.Fatalf("%d allowed across two replicas, want max_per_hour = 3", allowed.Load())
	}
	if used, _ := reps[0].Used(ctx, time.Hour); used != 3 {
		t.Errorf("Used = %d, want 3", used)
	}
	// A fresh window once the old one is over.
	time.Sleep(1100 * time.Millisecond)
	if ok, _ := reps[1].Allow(ctx, 3, time.Second); !ok {
		t.Fatal("new window refused")
	}
	if used, _ := reps[1].Used(ctx, time.Second); used != 1 {
		t.Errorf("Used after reset = %d, want 1", used)
	}
}

type tp struct{ V string }

var testCodec = Codec{
	Encode: func(p any) (string, error) { return p.(*tp).V, nil },
	Decode: func(s string) (any, error) { return &tp{V: s}, nil },
}

func TestButtons_IssuedOnOneClaimedOnOther(t *testing.T) {
	_, a, b := twoPools(t)
	issuer := &Buttons{DB: a, Scope: "telegram", TTL: time.Hour, Codec: testCodec}
	poller := &Buttons{DB: b, Scope: "telegram", TTL: time.Hour, Codec: testCodec}
	nonces, err := issuer.Issue([]tgactions.Kind{tgactions.KindAck, tgactions.KindEscalate}, &tp{V: "payload-中文"})
	if err != nil {
		t.Fatal(err)
	}
	signer := tgactions.NewSigner("k")
	if _, err := signer.Verify(signer.Sign(nonces[tgactions.KindAck])); err != nil {
		t.Fatalf("issued nonce doesn't round-trip through Signer: %v", err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(s *Buttons) {
			defer wg.Done()
			kind, p, err := s.Claim(nonces[tgactions.KindEscalate])
			switch {
			case err == nil:
				if kind != tgactions.KindEscalate || p.(*tp).V != "payload-中文" {
					t.Errorf("claim = %v %+v", kind, p)
				}
				wins.Add(1)
			case !errors.Is(err, tgactions.ErrUsed):
				t.Errorf("losing claim: %v, want ErrUsed", err)
			}
		}([]*Buttons{issuer, poller}[i%2])
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d claims won, want 1", wins.Load())
	}
	poller.Release(nonces[tgactions.KindEscalate])
	if _, _, err := issuer.Claim(nonces[tgactions.KindEscalate]); err != nil {
		t.Fatalf("claim after Release: %v", err)
	}
	if _, _, err := poller.Claim("AAAAAAAAAAAA"); !errors.Is(err, tgactions.ErrUnknown) {
		t.Fatalf("unknown nonce: %v", err)
	}
	other := &Buttons{DB: b, Scope: "slack", TTL: time.Hour, Codec: testCodec}
	if _, _, err := other.Claim(nonces[tgactions.KindAck]); !errors.Is(err, tgactions.ErrUnknown) {
		t.Fatalf("another scope's nonce: %v, want ErrUnknown", err)
	}
	short := &Buttons{DB: a, Scope: "telegram", TTL: 500 * time.Millisecond, Codec: testCodec}
	n2, _ := short.Issue([]tgactions.Kind{tgactions.KindAck}, &tp{V: "x"})
	time.Sleep(700 * time.Millisecond)
	if _, _, err := poller.Claim(n2[tgactions.KindAck]); !errors.Is(err, tgactions.ErrUnknown) {
		t.Fatalf("expired nonce: %v, want ErrUnknown", err)
	}
	if n, err := poller.Prune(context.Background()); err != nil || n != 1 {
		t.Fatalf("Prune = %d, %v; want 1", n, err)
	}
}

func TestWindows_AdoptAndReplace(t *testing.T) {
	_, a, b := twoPools(t)
	ctx := context.Background()
	cfgA := []config.MaintenanceWindow{{Name: "nightly", Schedule: "DAILY 02:00-03:00", Action: "mute"}}
	wa, wb := &Windows{DB: a}, &Windows{DB: b}

	set, err := wa.Adopt(ctx, cfgA)
	if err != nil || len(set.Defs) != 1 || set.Version != 1 {
		t.Fatalf("first Adopt = %+v, %v", set, err)
	}
	put := []config.MaintenanceWindow{{Name: "tonight", Start: "2026-01-01T00:00:00Z", End: "2026-01-01T01:00:00Z", Action: "suppress"}}
	ver, err := wb.Replace(ctx, put, cfgA)
	if err != nil || ver != 2 {
		t.Fatalf("Replace = %d, %v", ver, err)
	}
	if v, _ := wa.Version(ctx); v != 2 {
		t.Fatalf("Version on the other replica = %d", v)
	}
	// A restart with the same config keeps the PUT.
	set, _ = wa.Adopt(ctx, cfgA)
	if len(set.Defs) != 1 || set.Defs[0].Name != "tonight" || set.Version != 2 {
		t.Fatalf("Adopt with unchanged config = %+v, want the PUT kept", set)
	}
	// A changed config.yaml wins.
	set, _ = wb.Adopt(ctx, nil)
	if len(set.Defs) != 0 || set.Version != 3 {
		t.Fatalf("Adopt with changed config = %+v, want config's (empty) set", set)
	}
}

func TestOutboxClaimOrphans(t *testing.T) {
	dsn, a, _ := twoPools(t)
	ctx := context.Background()
	ob, err := outbox.OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ob.Close() }()
	alive := &Heartbeat{DB: a, ID: "alive"}
	if err := alive.Beat(ctx); err != nil {
		t.Fatal(err)
	}
	dead := &Heartbeat{DB: a, ID: "dead"}
	if err := dead.Beat(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Exec(`UPDATE ha_replicas SET heartbeat_at = now() - interval '1 hour' WHERE replica_id = 'dead'`); err != nil {
		t.Fatal(err)
	}
	add := func(owner, fp string) {
		ob.SetOwner(owner)
		if _, err := ob.Add(ctx, fp, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	// Claimers are live replicas themselves (they heartbeat before
	// serving), so what one claims is never an orphan to the other.
	for _, id := range []string{"leader", "other"} {
		if err := (&Heartbeat{DB: a, ID: id}).Beat(ctx); err != nil {
			t.Fatal(err)
		}
	}
	add("alive", "live-row")
	add("dead", "dead-row")
	add("", "legacy-row")
	add("leader", "own-row")

	var mu sync.Mutex
	got := map[string]string{}
	var wg sync.WaitGroup
	for _, who := range []string{"leader", "other"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, err := ob.ClaimOrphans(ctx, who, 15*time.Second)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, it := range items {
				if prev, dup := got[it.Fingerprint]; dup {
					t.Errorf("%s claimed by both %s and %s", it.Fingerprint, prev, who)
				}
				got[it.Fingerprint] = who
				if it.Attempts != 0 {
					t.Errorf("%s attempts = %d, want the pre-claim count 0", it.Fingerprint, it.Attempts)
				}
			}
		}()
	}
	wg.Wait()
	if _, ok := got["live-row"]; ok {
		t.Error("a live replica's row was taken over")
	}
	if got["dead-row"] == "" || got["legacy-row"] == "" {
		t.Errorf("orphans not claimed: %v", got)
	}
	if _, ok := got["own-row"]; ok {
		t.Error("the live leader's own in-flight row was taken")
	}
	items, _ := ob.ClaimOrphans(ctx, "third", 15*time.Second)
	if len(items) != 0 {
		t.Errorf("rows of live claimers taken again: %+v", items)
	}
	reps, err := LiveReplicas(ctx, a, 15*time.Second)
	if err != nil || len(reps) != 3 {
		t.Errorf("LiveReplicas = %+v, %v; want alive, leader, other", reps, err)
	}
	// Once the claimer dies too, its rows are orphans again, with the
	// attempt counted.
	if _, err := a.Exec(`UPDATE ha_replicas SET heartbeat_at = now() - interval '1 hour' WHERE replica_id IN ('leader', 'other')`); err != nil {
		t.Fatal(err)
	}
	items, _ = ob.ClaimOrphans(ctx, "third", 15*time.Second)
	if len(items) != 3 {
		t.Fatalf("after the claimers died: %d rows re-claimed, want 3 (dead, legacy, own)", len(items))
	}
	for _, it := range items {
		want := 1
		if it.Fingerprint == "own-row" {
			want = 0
		}
		if it.Attempts != want {
			t.Errorf("%s attempts = %d, want %d", it.Fingerprint, it.Attempts, want)
		}
	}
}

// elector builds an elector on its own pool.
func newElector(t *testing.T, dsn, id string, lease time.Duration) *Elector {
	t.Helper()
	db, err := Open(dsn, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Elector{DB: db, Name: "test", ID: id, Lease: lease}
}

func waitFor(t *testing.T, within time.Duration, what string, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < within {
		if cond() {
			return time.Since(start)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s: not within %s", what, within)
	return 0
}

func TestElector_FailoverOnLostConnection(t *testing.T) {
	dsn := pgtest.Schema(t)
	const lease = 2 * time.Second
	proxy, viaProxy := pgtest.NewProxy(t, dsn)

	var aTasks, bTasks atomic.Int32
	a := newElector(t, viaProxy, "replica-a", lease)
	a.Go(func(ctx context.Context) { aTasks.Add(1); <-ctx.Done(); aTasks.Add(-1) })
	b := newElector(t, dsn, "replica-b", lease)
	b.Go(func(ctx context.Context) { bTasks.Add(1); <-ctx.Done(); bTasks.Add(-1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); a.Run(ctx) }()
	waitFor(t, 5*time.Second, "a becomes leader", a.IsLeader)
	wg.Add(1)
	go func() { defer wg.Done(); b.Run(ctx) }()
	time.Sleep(lease) // b campaigns for a full lease and must not win
	if b.IsLeader() || bTasks.Load() != 0 {
		t.Fatal("b became leader while a held the lease")
	}
	if aTasks.Load() != 1 {
		t.Fatalf("a runs %d leader tasks, want 1", aTasks.Load())
	}

	// Partition a from the database.
	proxy.Cut()
	cutAt := time.Now()
	stepDown := waitFor(t, lease, "a stops being leader within the lease", func() bool { return !a.IsLeader() && aTasks.Load() == 0 })
	takeover := waitFor(t, lease+lease/3+time.Second, "b takes over", func() bool { return b.IsLeader() && bTasks.Load() == 1 })
	t.Logf("a stepped down %s after the cut; b leader %s after the cut (lease %s)", stepDown.Round(time.Millisecond), time.Since(cutAt).Round(time.Millisecond), lease)
	_ = takeover
	if a.IsLeader() {
		t.Fatal("both leaders at once")
	}
	if b.Epoch() <= 1 {
		t.Errorf("epoch = %d, want it to have gone up on the handover", b.Epoch())
	}
	info, ok, err := CurrentLeader(context.Background(), b.DB, "test")
	if err != nil || !ok || info.Holder != "replica-b" || info.ExpiresIn <= 0 {
		t.Fatalf("CurrentLeader = %+v %v %v", info, ok, err)
	}

	// a comes back: it stays a follower.
	proxy.Restore()
	time.Sleep(lease)
	if a.IsLeader() || !b.IsLeader() {
		t.Fatal("leadership moved back after a reconnected")
	}

	cancel()
	wg.Wait()
	if info, ok, _ := CurrentLeader(context.Background(), b.DB, "test"); !ok || info.ExpiresIn > 0 {
		t.Error("lease still live after both stopped; shutdown should expire it")
	}
}

func TestElector_GracefulHandoverAndBackendKill(t *testing.T) {
	dsn := pgtest.Schema(t)
	const lease = 3 * time.Second
	a := newElector(t, dsn, "replica-a", lease)
	b := newElector(t, dsn, "replica-b", lease)
	aCtx, stopA := context.WithCancel(context.Background())
	bCtx, stopB := context.WithCancel(context.Background())
	defer stopB()
	aDone := make(chan struct{})
	go func() { defer close(aDone); a.Run(aCtx) }()
	waitFor(t, 5*time.Second, "a leader", a.IsLeader)
	bDone := make(chan struct{})
	go func() { defer close(bDone); b.Run(bCtx) }()

	// Killing a's database session (a restart, a pooler hiccup) is not a
	// lost lease: a reconnects on the next renewal and stays leader.
	if _, err := b.DB.Exec(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'replica-a'`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(lease + lease/2)
	if !a.IsLeader() || b.IsLeader() {
		t.Fatalf("after killing a's backend: a=%v b=%v, want a still leader", a.IsLeader(), b.IsLeader())
	}

	// Graceful shutdown releases the lease: b takes over within a tick,
	// not a whole lease.
	stopA()
	<-aDone
	d := waitFor(t, lease, "b takes over after a released", b.IsLeader)
	if d > lease/3+500*time.Millisecond {
		t.Errorf("takeover after release took %s, want about one tick (%s)", d, lease/3)
	}
	if b.Epoch() != 2 {
		t.Errorf("epoch after a handover = %d, want 2", b.Epoch())
	}
	stopB()
	<-bDone
}
