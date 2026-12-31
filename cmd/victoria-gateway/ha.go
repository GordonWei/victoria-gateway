package main

// ha.go wires ha.enabled: the shared state and leader election that let
// more than one replica run behind one Service. pkg/hastate has the SQL
// and the reasoning for each table; this file decides, per piece of
// handler state, what the shared version replaces and what happens when
// the database can't be reached.
//
// With ha unset, h.ha is nil and every hook below returns "not shared"
// at once: the in-memory code paths in main.go run exactly as before and
// nothing here touches the database.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/hastate"
	"github.com/gordonwei/victoria-gateway/pkg/maintenance"
	"github.com/gordonwei/victoria-gateway/pkg/outbox"
	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// haLeaseName is the ha_leader row every replica of one deployment
// competes for.
const haLeaseName = "victoria-gateway"

// haOpTimeout bounds each shared-state call on the alert path: a slow
// database must not hold up the webhook for long before the in-memory
// fallback takes over.
const haOpTimeout = 3 * time.Second

// haCleanupEvery is how often the leader deletes expired dedup claims
// and buttons, and replicas gone for a day.
const haCleanupEvery = time.Minute

// sharedDedup is the duplicate-delivery filter shared between replicas
// (hastate.Dedup in production).
type sharedDedup interface {
	Claim(ctx context.Context, fp string, window time.Duration) (bool, error)
	Clear(ctx context.Context, fp string) error
}

// sharedRate is escalation.max_per_hour shared between replicas
// (hastate.RateWindow in production).
type sharedRate interface {
	Allow(ctx context.Context, max int, period time.Duration) (bool, error)
}

// sharedWindows is the maintenance window set shared between replicas
// (hastate.Windows in production).
type sharedWindows interface {
	Version(ctx context.Context) (int64, error)
	Load(ctx context.Context) (hastate.WindowSet, error)
	Replace(ctx context.Context, defs, fromConfig []config.MaintenanceWindow) (int64, error)
}

// orphanClaimer is the outbox side of ha: taking over a dead replica's
// unfinished analyses (outbox.PGStore in production).
type orphanClaimer interface {
	ClaimOrphans(ctx context.Context, owner string, liveWithin time.Duration) ([]outbox.Item, error)
}

// haState is everything ha.enabled adds to a handler.
type haState struct {
	id      string
	lease   time.Duration
	refresh time.Duration

	dedup      sharedDedup
	escalation sharedRate
	windows    sharedWindows
	// configWindows is config.yaml's maintenance_windows, kept so a PUT
	// can record which config it was made against.
	configWindows  []config.MaintenanceWindow
	windowsVersion int64 // guarded by handler.maintenanceMu

	elector   *hastate.Elector
	heartbeat *hastate.Heartbeat
	db        *sql.DB // nil in tests that only use fakes

	stopBeat context.CancelFunc
	wg       sync.WaitGroup
}

// newReplicaID names this process: the hostname (the pod name on
// Kubernetes) plus a random suffix, so a pod restarted under the same
// name is still a different replica — its predecessor's unfinished work
// must be seen as orphaned, not as its own.
func newReplicaID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "replica"
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return host + "-" + hex.EncodeToString(b)
}

// setupHA connects the shared state for cfg.HA. Called after the RAG
// block (the outbox and Telegram buttons it re-points must exist). It
// refuses to start when the tables are missing: ha.enabled is an
// explicit request to run several replicas, and silently running them
// with per-process state is exactly what it exists to prevent.
func (h *handler) setupHA(cfg *config.Config) error {
	id := newReplicaID()
	db, err := hastate.Open(cfg.RAG.PostgresDSN, "victoria-gateway "+id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	missing, err := hastate.Missing(ctx, db)
	if err != nil {
		_ = db.Close()
		return err
	}
	if len(missing) > 0 {
		_ = db.Close()
		return hastate.MissingError(missing)
	}
	lease := time.Duration(cfg.HA.EffectiveLeaseSec()) * time.Second
	s := &haState{
		id:            id,
		lease:         lease,
		refresh:       time.Duration(cfg.HA.EffectiveRefreshSec()) * time.Second,
		dedup:         &hastate.Dedup{DB: db, Owner: id},
		escalation:    &hastate.RateWindow{DB: db, Name: "escalation"},
		windows:       &hastate.Windows{DB: db},
		configWindows: cfg.MaintenanceWindows,
		db:            db,
		heartbeat:     &hastate.Heartbeat{DB: db, ID: id, Interval: lease / 3},
	}
	s.elector = &hastate.Elector{DB: db, Name: haLeaseName, ID: id, Lease: lease, OnChange: h.metrics.SetHALeader}
	// The first heartbeat goes in before anything is accepted, so this
	// replica's outbox rows are never mistaken for a dead one's.
	if err := s.heartbeat.Beat(ctx); err != nil {
		_ = db.Close()
		return err
	}
	if err := h.adoptSharedWindows(ctx, s); err != nil {
		_ = db.Close()
		return err
	}
	if pg, ok := h.outbox.(*outbox.PGStore); ok {
		pg.SetOwner(id)
	}
	if ta := h.tgActions; ta != nil {
		btn := &hastate.Buttons{
			DB: db, Scope: "telegram",
			TTL:   time.Duration(cfg.TelegramActions.EffectiveButtonTTLSec()) * time.Second,
			Codec: h.actionPayloadCodec(),
		}
		ta.store = btn
		ta.proc.Store = btn
	}
	if sa := h.slackActions; sa != nil {
		btn := &hastate.Buttons{
			DB: db, Scope: "slack",
			TTL:   time.Duration(cfg.SlackActions.EffectiveButtonTTLSec()) * time.Second,
			Codec: h.actionPayloadCodec(),
		}
		sa.store = btn
		sa.proc.Store = btn
	}
	h.ha = s
	h.metrics.SetHAEnabled()
	log.Printf("ha: enabled as replica %s (lease %s); dedup, escalation.max_per_hour, maintenance windows and Telegram/Slack buttons are shared in Postgres", id, lease)
	return nil
}

// adoptSharedWindows settles the maintenance windows at start: the
// stored set if it was made against this same config.yaml (a PUT that
// should survive this restart), otherwise config.yaml's.
func (h *handler) adoptSharedWindows(ctx context.Context, s *haState) error {
	w, ok := s.windows.(*hastate.Windows)
	if !ok {
		return nil
	}
	set, err := w.Adopt(ctx, s.configWindows)
	if err != nil {
		return err
	}
	parsed, err := maintenance.ParseWindows(set.Defs)
	if err != nil {
		return fmt.Errorf("ha: stored maintenance windows don't parse: %w", err)
	}
	h.maintenanceMu.Lock()
	h.maintenanceWindows, h.maintenanceWindowDefs, s.windowsVersion = parsed, set.Defs, set.Version
	h.maintenanceMu.Unlock()
	return nil
}

// startHA starts the leader election, the heartbeat and the maintenance
// window refresh. Leader-only work (Telegram polling, re-running dead
// replicas' analyses, cleanup) runs only while this replica holds the
// lease. Election stops with ctx (shutdown releases the lease at once);
// the heartbeat keeps going until stopHA, after in-flight analyses have
// drained.
func (h *handler) startHA(ctx context.Context) {
	s := h.ha
	if s == nil {
		return
	}
	if h.tgActions != nil {
		s.elector.Go(h.tgActions.run)
	}
	if oc, ok := h.outbox.(orphanClaimer); ok {
		s.elector.Go(func(ctx context.Context) { h.replayOrphansLoop(ctx, oc) })
	}
	if s.db != nil {
		s.elector.Go(func(ctx context.Context) { haCleanupLoop(ctx, s.db) })
	}
	beatCtx, stopBeat := context.WithCancel(context.Background())
	s.stopBeat = stopBeat
	s.wg.Add(3)
	go func() { defer s.wg.Done(); s.elector.Run(ctx) }()
	go func() { defer s.wg.Done(); s.heartbeat.Run(beatCtx) }()
	go func() { defer s.wg.Done(); h.refreshWindowsLoop(ctx) }()
}

// stopHA ends the heartbeat (removing this replica's row) and waits for
// the HA goroutines, then closes the pool. Call after the in-flight
// analyses have drained. Nil-safe.
func (h *handler) stopHA() {
	s := h.ha
	if s == nil {
		return
	}
	if s.stopBeat != nil {
		s.stopBeat()
	}
	s.wg.Wait()
	if s.db != nil {
		_ = s.db.Close()
	}
}

// haClaimFingerprint is claimFingerprint's shared path. shared is false
// when ha is off, or when the database call failed: the caller then
// falls back to its in-memory filter (still correct for deliveries that
// land on this replica; duplicates across replicas are possible until
// the database is back).
func (h *handler) haClaimFingerprint(fp string) (claimed, shared bool) {
	if h.ha == nil || h.ha.dedup == nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), haOpTimeout)
	defer cancel()
	ok, err := h.ha.dedup.Claim(ctx, fp, dedupWindow)
	if err != nil {
		log.Printf("ha: %v (using this replica's in-memory dedup)", err)
		h.metrics.IncHAFallback("dedup")
		return false, false
	}
	return ok, true
}

// haClearFingerprint drops a resolved alert's shared dedup claim.
func (h *handler) haClearFingerprint(fp string) {
	if h.ha == nil || h.ha.dedup == nil || fp == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), haOpTimeout)
	defer cancel()
	if err := h.ha.dedup.Clear(ctx, fp); err != nil {
		log.Printf("ha: %v", err)
		h.metrics.IncHAFallback("dedup")
	}
}

// haAllowEscalation is allowEscalation's shared path; shared false means
// use the in-memory counter (ha off, or the database is unreachable —
// then each replica enforces max_per_hour on its own, so the total can
// reach replicas × max_per_hour until it's back).
func (h *handler) haAllowEscalation() (allowed, shared bool) {
	if h.ha == nil || h.ha.escalation == nil {
		return false, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), haOpTimeout)
	defer cancel()
	ok, err := h.ha.escalation.Allow(ctx, h.escalation.MaxPerHour, time.Hour)
	if err != nil {
		log.Printf("ha: %v (using this replica's in-memory escalation.max_per_hour counter)", err)
		h.metrics.IncHAFallback("escalation")
		return false, false
	}
	return ok, true
}

// haReplaceWindows stores a PUT /maintenance-windows for every replica.
// An error means the PUT must fail: applying it only here would leave
// replicas disagreeing about which alerts are suppressed.
func (h *handler) haReplaceWindows(ctx context.Context, defs []config.MaintenanceWindow) (int64, error) {
	if h.ha == nil || h.ha.windows == nil {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, haOpTimeout)
	defer cancel()
	return h.ha.windows.Replace(ctx, defs, h.ha.configWindows)
}

// haRefreshWindows loads the shared maintenance windows if they changed
// since this replica last looked. Errors keep the current set.
func (h *handler) haRefreshWindows(ctx context.Context) {
	s := h.ha
	if s == nil || s.windows == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, haOpTimeout)
	defer cancel()
	ver, err := s.windows.Version(ctx)
	if err != nil {
		log.Printf("ha: %v (keeping the current maintenance windows)", err)
		h.metrics.IncHAFallback("maintenance_windows")
		return
	}
	h.maintenanceMu.RLock()
	same := ver == s.windowsVersion
	h.maintenanceMu.RUnlock()
	if same {
		return
	}
	set, err := s.windows.Load(ctx)
	if err != nil {
		log.Printf("ha: %v (keeping the current maintenance windows)", err)
		h.metrics.IncHAFallback("maintenance_windows")
		return
	}
	parsed, err := maintenance.ParseWindows(set.Defs)
	if err != nil {
		log.Printf("ha: stored maintenance windows don't parse, keeping the current ones: %v", err)
		return
	}
	h.maintenanceMu.Lock()
	if set.Version > s.windowsVersion {
		h.maintenanceWindows, h.maintenanceWindowDefs, s.windowsVersion = parsed, set.Defs, set.Version
		log.Printf("ha: maintenance windows updated by another replica, now %d window(s)", len(parsed))
	}
	h.maintenanceMu.Unlock()
}

func (h *handler) refreshWindowsLoop(ctx context.Context) {
	t := time.NewTicker(h.ha.refresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.haRefreshWindows(ctx)
		}
	}
}

// replayOrphansLoop is the leader's replacement for the start-time
// replayOutbox: with several replicas, "rows left at start" can't tell a
// crashed process's work from a live replica's, so instead the leader
// keeps taking over rows whose owner has stopped heartbeating — right
// after it becomes leader (a leader that died leaves its own rows) and
// then once per lease.
func (h *handler) replayOrphansLoop(ctx context.Context, oc orphanClaimer) {
	s := h.ha
	for {
		cctx, cancel := context.WithTimeout(ctx, haOpTimeout)
		items, err := oc.ClaimOrphans(cctx, s.id, s.lease)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("ha: %v", err)
		}
		if len(items) > 0 {
			log.Printf("outbox: taking over %d unfinished analysis(es) of stopped replicas", len(items))
			h.replayItems(ctx, items, false)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.lease):
		}
	}
}

func haCleanupLoop(ctx context.Context, db *sql.DB) {
	dedup := &hastate.Dedup{DB: db}
	btn := &hastate.Buttons{DB: db}
	for {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if _, err := dedup.Prune(cctx, dedupWindow); err != nil && ctx.Err() == nil {
			log.Printf("ha: %v", err)
		}
		if _, err := btn.Prune(cctx); err != nil && ctx.Err() == nil {
			log.Printf("ha: %v", err)
		}
		if _, err := hastate.PruneReplicas(cctx, db, 24*time.Hour); err != nil && ctx.Err() == nil {
			log.Printf("ha: %v", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-time.After(haCleanupEvery):
		}
	}
}

// storedActionPayload is actionPayload as kept in ha_buttons. The
// escalation chain isn't stored (it holds live LLM clients); the replica
// handling the press rebuilds it from the labels, the same way
// summarizeOne picked it.
type storedActionPayload struct {
	AlertName  string            `json:"alert_name"`
	Host       string            `json:"host"`
	Labels     map[string]string `json:"labels"`
	Esc        *storedEscalation `json:"esc,omitempty"`
	IncidentID int64             `json:"incident_id,omitempty"`
}

type storedEscalation struct {
	Alert      aiops.Alert      `json:"alert"`
	Logs       []aiops.LogEntry `json:"logs"`
	RAGContext string           `json:"rag_context"`
}

func (h *handler) actionPayloadCodec() hastate.Codec {
	return hastate.Codec{
		Encode: func(payload any) (string, error) {
			p, ok := payload.(*actionPayload)
			if !ok {
				return "", fmt.Errorf("unexpected button payload %T", payload)
			}
			sp := storedActionPayload{AlertName: p.alertName, Host: p.host, Labels: p.labels, IncidentID: p.incidentID}
			if p.esc != nil {
				sp.Esc = &storedEscalation{Alert: p.esc.alert, Logs: p.esc.logs, RAGContext: p.esc.ragContext}
			}
			b, err := json.Marshal(sp)
			return string(b), err
		},
		Decode: func(data string) (any, error) {
			var sp storedActionPayload
			if err := json.Unmarshal([]byte(data), &sp); err != nil {
				return nil, err
			}
			p := &actionPayload{alertName: sp.AlertName, host: sp.Host, labels: sp.Labels, incidentID: sp.IncidentID}
			if sp.Esc != nil {
				// allowed_sources applies to a stored button exactly as it
				// did when the button was issued.
				allowed, _ := splitBySource(h.route(sp.Labels).escalations, sp.Esc.Alert.Source)
				p.esc = &escalationInput{
					alert: sp.Esc.Alert, logs: sp.Esc.Logs, ragContext: sp.Esc.RAGContext,
					steps: allowed,
				}
			}
			return p, nil
		},
	}
}

// Compile-time checks that the production types satisfy the seams.
var (
	_ sharedDedup   = (*hastate.Dedup)(nil)
	_ sharedRate    = (*hastate.RateWindow)(nil)
	_ sharedWindows = (*hastate.Windows)(nil)
	_ orphanClaimer = (*outbox.PGStore)(nil)
	_               = tgactions.ButtonStore((*hastate.Buttons)(nil))
)
