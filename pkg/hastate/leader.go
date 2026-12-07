package hastate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// Elector holds the leader lease (table ha_leader) for one replica and
// runs the leader-only tasks while it does.
//
// Why a lease row and not pg_try_advisory_lock: an advisory lock lives as
// long as the database session that took it, and Postgres only notices a
// session is gone when the TCP connection visibly closes. After a network
// partition or a frozen node, that can take as long as the server's TCP
// keepalive settings (hours by default) — and until then nobody else can
// become leader. A lease is plain data with an expiry on the database's
// clock: the holder keeps pushing expires_at forward, and once it stops
// for Lease, any other replica takes over, whatever happened to the old
// holder's connection. The holder, for its part, stops its leader-only
// work on its own once it hasn't managed to renew for Lease-Tick, so it
// is stopped before anyone else can take the lease.
type Elector struct {
	DB    *sql.DB
	Name  string        // lease name; one per gateway deployment
	ID    string        // this replica's id, unique per process
	Lease time.Duration // how long a renewal holds the lease
	// Tick is how often the lease is renewed (by the leader) or tried
	// (by everyone else). 0 means Lease/3.
	Tick time.Duration
	// OnChange, if set, is told every leadership change.
	OnChange func(leader bool)

	mu     sync.Mutex
	tasks  []func(context.Context)
	leader bool
	epoch  int64
}

// Go registers a task to run while this replica is leader. Each time
// leadership is gained, every task starts with a context that is
// cancelled when leadership is lost (or Run's context ends); Run waits
// for the tasks to return before trying to become leader again. Call
// before Run.
func (e *Elector) Go(task func(ctx context.Context)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tasks = append(e.tasks, task)
}

// IsLeader reports whether this replica currently holds the lease.
func (e *Elector) IsLeader() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leader
}

// Epoch is the lease generation this replica last held: it goes up every
// time the lease changes hands.
func (e *Elector) Epoch() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.epoch
}

func (e *Elector) tick() time.Duration {
	if e.Tick > 0 {
		return e.Tick
	}
	return e.Lease / 3
}

// Run campaigns until ctx ends, then stops the leader tasks and releases
// the lease (so the next leader doesn't have to wait it out).
func (e *Elector) Run(ctx context.Context) {
	tick := e.tick()
	var (
		lastRenew time.Time // start of the last successful renewal, local monotonic clock
		stopTasks func()
	)
	stepDown := func(why string) {
		if stopTasks == nil {
			return
		}
		log.Printf("ha: %s is no longer leader (%s)", e.ID, why)
		stopTasks()
		stopTasks = nil
		e.setLeader(false, 0)
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		attempt := time.Now()
		qctx, cancel := context.WithTimeout(ctx, tick/2)
		epoch, ok, err := e.tryAcquire(qctx)
		cancel()
		switch {
		case ctx.Err() != nil:
		case err != nil:
			if stopTasks != nil && time.Since(lastRenew) >= e.Lease-tick {
				// Can't tell whether we still hold it: stop before the
				// lease can have run out for the others.
				stepDown(fmt.Sprintf("lease not renewed for %s: %v", time.Since(lastRenew).Round(time.Millisecond), err))
			} else {
				log.Printf("ha: lease renewal failed: %v", err)
			}
		case ok:
			lastRenew = attempt
			if stopTasks == nil {
				log.Printf("ha: %s is now leader (epoch %d)", e.ID, epoch)
				e.setLeader(true, epoch)
				stopTasks = e.startTasks(ctx)
			}
		default:
			stepDown("another replica holds the lease")
		}
		select {
		case <-ctx.Done():
			stepDown("shutting down")
			e.release()
			return
		case <-t.C:
		}
	}
}

func (e *Elector) setLeader(v bool, epoch int64) {
	e.mu.Lock()
	changed := e.leader != v
	e.leader = v
	if v {
		e.epoch = epoch
	}
	e.mu.Unlock()
	if changed && e.OnChange != nil {
		e.OnChange(v)
	}
}

func (e *Elector) startTasks(parent context.Context) func() {
	e.mu.Lock()
	tasks := append([]func(context.Context){}, e.tasks...)
	e.mu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task(ctx)
		}()
	}
	return func() { cancel(); wg.Wait() }
}

// tryAcquire takes the lease if it is free or expired, or renews it if
// this replica holds it. One statement: of two replicas racing for an
// expired lease, the second one's WHERE sees the first one's row.
func (e *Elector) tryAcquire(ctx context.Context) (epoch int64, ok bool, err error) {
	err = e.DB.QueryRowContext(ctx, `
INSERT INTO ha_leader AS l (name, holder, epoch, expires_at) VALUES ($1, $2, 1, now() + make_interval(secs => $3))
ON CONFLICT (name) DO UPDATE SET
    holder     = EXCLUDED.holder,
    epoch      = CASE WHEN l.holder = EXCLUDED.holder THEN l.epoch ELSE l.epoch + 1 END,
    expires_at = EXCLUDED.expires_at
 WHERE l.holder = EXCLUDED.holder OR l.expires_at <= now()
RETURNING epoch`, e.Name, e.ID, secs(e.Lease)).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return epoch, true, nil
}

func (e *Elector) release() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := e.DB.ExecContext(ctx, `UPDATE ha_leader SET expires_at = now() WHERE name = $1 AND holder = $2`, e.Name, e.ID); err != nil {
		log.Printf("ha: release lease: %v (another replica takes over once it expires)", err)
	}
}

// LeaderInfo is what the lease row says right now.
type LeaderInfo struct {
	Holder    string
	Epoch     int64
	ExpiresIn time.Duration // negative: expired, nobody renewed it
}

// CurrentLeader reads the lease row; ok is false when there is none.
func CurrentLeader(ctx context.Context, db *sql.DB, name string) (info LeaderInfo, ok bool, err error) {
	var ms float64
	err = db.QueryRowContext(ctx,
		`SELECT holder, epoch, EXTRACT(EPOCH FROM (expires_at - now())) * 1000 FROM ha_leader WHERE name = $1`, name).
		Scan(&info.Holder, &info.Epoch, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return LeaderInfo{}, false, nil
	}
	if err != nil {
		return LeaderInfo{}, false, fmt.Errorf("hastate: read leader: %w", err)
	}
	info.ExpiresIn = time.Duration(ms * float64(time.Millisecond))
	return info, true, nil
}
