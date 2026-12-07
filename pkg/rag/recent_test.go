package rag

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var recordColumnNames = []string{"id", "alert_name", "host", "log_excerpt", "summary", "resolution", "status", "gitea_issue_number", "created_at", "confirmed_at", "embedding_model"}

func TestPGStore_LatestConfirmedSince_Found(t *testing.T) {
	store, mock := newMockStore(t)
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	confirmed := since.Add(3 * time.Hour)
	mock.ExpectQuery(`FROM incidents\s+WHERE status = 'confirmed' AND alert_name = \$1 AND host = \$2 AND confirmed_at >= \$3\s+ORDER BY confirmed_at DESC, id DESC\s+LIMIT 1`).
		WithArgs("LogSourceSilent", "web01", since).
		WillReturnRows(sqlmock.NewRows(recordColumnNames).
			AddRow(int64(42), "LogSourceSilent", "web01", "", "s", "known: exporter restarts", "confirmed", int64(0), since, confirmed, "m"))

	rec, ok, err := store.LatestConfirmedSince(context.Background(), "LogSourceSilent", "web01", since)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v, want a record", ok, err)
	}
	if rec.ID != 42 || !rec.ConfirmedAt.Equal(confirmed) {
		t.Errorf("rec = %+v", rec)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

func TestPGStore_LatestConfirmedSince_NoneIsNotAnError(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectQuery(`FROM incidents`).WillReturnRows(sqlmock.NewRows(recordColumnNames))
	_, ok, err := store.LatestConfirmedSince(context.Background(), "a", "h", time.Now())
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v, want ok=false and no error", ok, err)
	}
}

func TestPGStore_LatestConfirmedSince_QueryError(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectQuery(`FROM incidents`).WillReturnError(errors.New("connection refused"))
	_, ok, err := store.LatestConfirmedSince(context.Background(), "a", "h", time.Now())
	if err == nil || ok {
		t.Fatalf("ok=%v err=%v, want the error", ok, err)
	}
}
