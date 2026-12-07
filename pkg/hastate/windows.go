package hastate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// Windows is the shared maintenance window set (table
// ha_maintenance_windows, a single row).
type Windows struct {
	DB *sql.DB
}

// WindowSet is one stored version of the set.
type WindowSet struct {
	Defs    []config.MaintenanceWindow
	Version int64
}

// ConfigHash identifies a config.yaml maintenance_windows list.
func ConfigHash(defs []config.MaintenanceWindow) string {
	b, _ := json.Marshal(nonNil(defs)) // a slice of plain string structs always marshals
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Adopt is called once at start with config.yaml's windows. If the
// stored set was derived from the same config.yaml (same hash), it is
// kept — that's a runtime PUT surviving a rolling restart. Otherwise
// config.yaml changed since, and its windows replace the stored ones,
// so editing the file and redeploying still works the way it always has.
func (w *Windows) Adopt(ctx context.Context, fromConfig []config.MaintenanceWindow) (WindowSet, error) {
	hash := ConfigHash(fromConfig)
	defs, err := json.Marshal(nonNil(fromConfig))
	if err != nil {
		return WindowSet{}, err
	}
	var data string
	var ver int64
	err = w.DB.QueryRowContext(ctx, `
INSERT INTO ha_maintenance_windows AS m (id, defs, config_hash) VALUES (1, $1, $2)
ON CONFLICT (id) DO UPDATE SET defs = EXCLUDED.defs, config_hash = EXCLUDED.config_hash,
    version = m.version + 1, updated_at = now()
 WHERE m.config_hash <> EXCLUDED.config_hash
RETURNING defs, version`, string(defs), hash).Scan(&data, &ver)
	if errors.Is(err, sql.ErrNoRows) {
		// Same config as the stored row: keep what's stored.
		return w.Load(ctx)
	}
	if err != nil {
		return WindowSet{}, fmt.Errorf("hastate: adopt maintenance windows: %w", err)
	}
	return decodeSet(data, ver)
}

// Load returns the stored set.
func (w *Windows) Load(ctx context.Context) (WindowSet, error) {
	var data string
	var ver int64
	err := w.DB.QueryRowContext(ctx, `SELECT defs, version FROM ha_maintenance_windows WHERE id = 1`).Scan(&data, &ver)
	if errors.Is(err, sql.ErrNoRows) {
		return WindowSet{}, nil
	}
	if err != nil {
		return WindowSet{}, fmt.Errorf("hastate: load maintenance windows: %w", err)
	}
	return decodeSet(data, ver)
}

// Version returns the stored set's version (0 if none), so a replica can
// poll cheaply and only Load when it changed.
func (w *Windows) Version(ctx context.Context) (int64, error) {
	var ver int64
	err := w.DB.QueryRowContext(ctx, `SELECT version FROM ha_maintenance_windows WHERE id = 1`).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("hastate: maintenance windows version: %w", err)
	}
	return ver, nil
}

// Replace stores defs (a PUT /maintenance-windows), keeping the config
// hash so a later restart with the same config.yaml keeps them.
func (w *Windows) Replace(ctx context.Context, defs []config.MaintenanceWindow, fromConfig []config.MaintenanceWindow) (int64, error) {
	data, err := json.Marshal(nonNil(defs))
	if err != nil {
		return 0, err
	}
	var ver int64
	err = w.DB.QueryRowContext(ctx, `
INSERT INTO ha_maintenance_windows AS m (id, defs, config_hash) VALUES (1, $1, $2)
ON CONFLICT (id) DO UPDATE SET defs = EXCLUDED.defs, version = m.version + 1, updated_at = now()
RETURNING version`, string(data), ConfigHash(fromConfig)).Scan(&ver)
	if err != nil {
		return 0, fmt.Errorf("hastate: replace maintenance windows: %w", err)
	}
	return ver, nil
}

func decodeSet(data string, ver int64) (WindowSet, error) {
	var defs []config.MaintenanceWindow
	if err := json.Unmarshal([]byte(data), &defs); err != nil {
		return WindowSet{}, fmt.Errorf("hastate: decode maintenance windows: %w", err)
	}
	return WindowSet{Defs: defs, Version: ver}, nil
}

func nonNil(defs []config.MaintenanceWindow) []config.MaintenanceWindow {
	if defs == nil {
		return []config.MaintenanceWindow{}
	}
	return defs
}
