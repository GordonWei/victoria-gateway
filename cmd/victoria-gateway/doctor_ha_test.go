package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/internal/pgtest"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/hastate"
)

func haDoctorConfig(dsn string) *config.Config {
	return &config.Config{
		RAG: &config.RAGConfig{Enabled: true, PostgresDSN: dsn},
		HA:  &config.HAConfig{Enabled: true},
	}
}

func checkLine(results []checkResult, name string) checkResult {
	for _, r := range results {
		if r.Category == "ha" && r.Name == name {
			return r
		}
	}
	return checkResult{}
}

func TestDoctorHA(t *testing.T) {
	opts := doctorOptions{timeout: 5 * time.Second}
	if got := haDoctorChecks(&config.Config{}, opts, doctorEnv{}); got != nil {
		t.Fatalf("ha off: %+v, want no lines", got)
	}
	probe := func(rep haReport, err error) doctorEnv {
		return doctorEnv{haProbe: func(context.Context, string, time.Duration) (haReport, error) { return rep, err }}
	}
	cfg := haDoctorConfig("postgres://x")

	got := haDoctorChecks(cfg, opts, probe(haReport{}, errors.New("connection refused")))
	if len(got) != 1 || got[0].Status != statusFail {
		t.Fatalf("unreachable: %+v", got)
	}
	got = haDoctorChecks(cfg, opts, probe(haReport{Missing: []string{"ha_leader"}}, nil))
	if len(got) != 1 || got[0].Status != statusFail || !strings.Contains(got[0].Detail, "schema.sql") {
		t.Fatalf("missing tables: %+v", got)
	}
	got = haDoctorChecks(cfg, opts, probe(haReport{}, nil))
	if checkLine(got, "leader").Status != statusWarn || checkLine(got, "replicas").Status != statusWarn {
		t.Fatalf("nobody running: %+v", got)
	}
	got = haDoctorChecks(cfg, opts, probe(haReport{
		HasLease: true, Leader: hastate.LeaderInfo{Holder: "pod-a-1", Epoch: 3, ExpiresIn: 10 * time.Second},
		Replicas: []hastate.Replica{{ID: "pod-a-1"}, {ID: "pod-b-2"}},
	}, nil))
	if l := checkLine(got, "leader"); l.Status != statusOK || !strings.Contains(l.Detail, "pod-a-1") {
		t.Fatalf("leader line: %+v", l)
	}
	if r := checkLine(got, "replicas"); r.Status != statusOK || !strings.Contains(r.Detail, "2 live") {
		t.Fatalf("replicas line: %+v", r)
	}
}

func TestDoctorHA_RealPostgres(t *testing.T) {
	dsn := pgtest.Schema(t)
	cfg := haDoctorConfig(dsn)
	cfg.HA.LeaseSec = 3
	opts := doctorOptions{timeout: 10 * time.Second}
	got := haDoctorChecks(cfg, opts, doctorEnv{})
	if checkLine(got, "schema").Status != statusOK || checkLine(got, "leader").Status != statusWarn {
		t.Fatalf("fresh database: %+v", got)
	}

	db, err := hastate.Open(dsn, "doctor-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	e := &hastate.Elector{DB: db, Name: haLeaseName, ID: "pod-x", Lease: 3 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	defer func() { cancel(); <-done }()
	if err := (&hastate.Heartbeat{DB: db, ID: "pod-x"}).Beat(context.Background()); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !e.IsLeader(); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("no leader")
		}
	}
	got = haDoctorChecks(cfg, opts, doctorEnv{})
	if l := checkLine(got, "leader"); l.Status != statusOK || !strings.Contains(l.Detail, "pod-x") {
		t.Fatalf("leader line: %+v", got)
	}
	if r := checkLine(got, "replicas"); r.Status != statusOK || !strings.Contains(r.Detail, "pod-x") {
		t.Fatalf("replicas line: %+v", got)
	}

	if _, err := db.Exec(`DROP TABLE ha_dedup`); err != nil {
		t.Fatal(err)
	}
	got = haDoctorChecks(cfg, opts, doctorEnv{})
	if s := checkLine(got, "schema"); s.Status != statusFail || !strings.Contains(s.Detail, "ha_dedup") {
		t.Fatalf("missing table: %+v", got)
	}
}
