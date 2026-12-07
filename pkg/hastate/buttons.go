package hastate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/tgactions"
)

// Codec turns a button payload into stored text and back. The payload
// is whatever the caller issued the button with (for Telegram,
// cmd/victoria-gateway's actionPayload); Decode runs on whichever replica
// handles the press, so it has to rebuild anything process-local (an LLM
// client, say) from the stored description.
type Codec struct {
	Encode func(payload any) (string, error)
	Decode func(data string) (any, error)
}

// Buttons is a tgactions.ButtonStore in Postgres (table ha_buttons):
// the same single-use, expiring nonce semantics as tgactions.Store, but
// a button issued by one replica can be claimed by another.
type Buttons struct {
	DB    *sql.DB
	Scope string // "telegram"; another chat integration uses its own
	TTL   time.Duration
	Codec Codec
	// Timeout bounds each statement; Issue/Claim/Release have no
	// context of their own. 0 means 5s.
	Timeout time.Duration
}

var _ tgactions.ButtonStore = (*Buttons)(nil)

func (b *Buttons) ctx() (context.Context, context.CancelFunc) {
	t := b.Timeout
	if t == 0 {
		t = 5 * time.Second
	}
	return context.WithTimeout(context.Background(), t)
}

// Issue stores one button per kind, all sharing payload.
func (b *Buttons) Issue(kinds []tgactions.Kind, payload any) (map[tgactions.Kind]string, error) {
	data, err := b.Codec.Encode(payload)
	if err != nil {
		return nil, fmt.Errorf("hastate: encode button payload: %w", err)
	}
	ctx, cancel := b.ctx()
	defer cancel()
	tx, err := b.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("hastate: issue buttons: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	out := make(map[tgactions.Kind]string, len(kinds))
	for _, k := range kinds {
		n, err := tgactions.NewNonce()
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ha_buttons (nonce, scope, kind, payload, expires_at) VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))`,
			n, b.Scope, string(k), data, secs(b.TTL)); err != nil {
			return nil, fmt.Errorf("hastate: issue button: %w", err)
		}
		out[k] = n
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("hastate: issue buttons: %w", err)
	}
	return out, nil
}

// Claim marks nonce used and returns its kind and decoded payload.
// Exactly one of several concurrent claims (on any replicas) wins: the
// UPDATE only matches a row that is still unused. A nonce that doesn't
// exist or has expired is tgactions.ErrUnknown, one already used
// tgactions.ErrUsed.
func (b *Buttons) Claim(nonce string) (tgactions.Kind, any, error) {
	ctx, cancel := b.ctx()
	defer cancel()
	var kind, data string
	err := b.DB.QueryRowContext(ctx, `
UPDATE ha_buttons SET used = true
 WHERE nonce = $1 AND scope = $2 AND NOT used AND expires_at > now()
RETURNING kind, payload`, nonce, b.Scope).Scan(&kind, &data)
	if errors.Is(err, sql.ErrNoRows) {
		var used bool
		err := b.DB.QueryRowContext(ctx,
			`SELECT used FROM ha_buttons WHERE nonce = $1 AND scope = $2 AND expires_at > now()`, nonce, b.Scope).Scan(&used)
		if err == nil && used {
			return "", nil, tgactions.ErrUsed
		}
		return "", nil, tgactions.ErrUnknown
	}
	if err != nil {
		return "", nil, fmt.Errorf("hastate: claim button: %w", err)
	}
	payload, err := b.Codec.Decode(data)
	if err != nil {
		return "", nil, fmt.Errorf("hastate: decode button payload: %w", err)
	}
	return tgactions.Kind(kind), payload, nil
}

// Release makes a claimed, unexpired button usable again.
func (b *Buttons) Release(nonce string) {
	ctx, cancel := b.ctx()
	defer cancel()
	if _, err := b.DB.ExecContext(ctx,
		`UPDATE ha_buttons SET used = false WHERE nonce = $1 AND scope = $2 AND expires_at > now()`, nonce, b.Scope); err != nil {
		log.Printf("hastate: release button: %v", err)
	}
}

// Prune deletes expired buttons of every scope.
func (b *Buttons) Prune(ctx context.Context) (int64, error) {
	r, err := b.DB.ExecContext(ctx, `DELETE FROM ha_buttons WHERE expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("hastate: prune buttons: %w", err)
	}
	return r.RowsAffected()
}
