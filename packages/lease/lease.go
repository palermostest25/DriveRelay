// Package lease implements exclusive write ownership of a virtual drive.
//
// Guarantees:
//   - At most one active lease per drive, enforced by a serialised SQLite transaction.
//   - Every grant gets a strictly increasing fencing epoch (persisted on the drive row,
//     so it survives restarts). Data-plane sessions carry their epoch and are rejected
//     as soon as it is no longer current.
//   - An expired lease is never handed to another client. It becomes "fenced" and needs
//     an explicit administrative Recover, because the old holder may still hold dirty
//     buffers or an open USB session.
package lease

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/palermostest25/DriveRelay/packages/store"
)

var (
	ErrHeld   = errors.New("drive is write-leased by another client")
	ErrFenced = errors.New("drive is fenced after an expired or abnormal session; an administrator must recover it")
	ErrStale  = errors.New("lease is stale (expired, fenced or superseded)")
)

type State string

const (
	Free   State = "free"
	Active State = "active"
	Fenced State = "fenced"
)

type Lease struct {
	DriveID      string `json:"drive_id"`
	State        State  `json:"state"`
	HolderUser   string `json:"holder_user_id,omitempty"`
	HolderClient string `json:"holder_client,omitempty"`
	Epoch        int64  `json:"epoch"`
	AcquiredAt   int64  `json:"acquired_at_ms,omitempty"`
	HeartbeatAt  int64  `json:"heartbeat_at_ms,omitempty"`
	ExpiresAt    int64  `json:"expires_at_ms,omitempty"`
}

type Grant struct {
	Epoch     int64
	ExpiresAt time.Time
	// Resumed is true when the same client re-acquired a lease it still held.
	// The previous session did not release cleanly, so the drive is flagged for a check.
	Resumed bool
}

// Fence identifies a lease that was fenced by the sweeper.
type Fence struct {
	DriveID string
	Epoch   int64
}

type Manager struct {
	db  *store.DB
	TTL time.Duration
	Now func() time.Time
}

func New(db *store.DB, ttl time.Duration) *Manager {
	return &Manager{db: db, TTL: ttl, Now: time.Now}
}

func (m *Manager) get(ctx context.Context, tx *sql.Tx, driveID string) (*Lease, error) {
	l := &Lease{DriveID: driveID}
	var user, client sql.NullString
	var acq, hb, exp sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT state,holder_user_id,holder_client,epoch,acquired_at,heartbeat_at,expires_at FROM leases WHERE drive_id=?`, driveID).
		Scan(&l.State, &user, &client, &l.Epoch, &acq, &hb, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	} else if err != nil {
		return nil, err
	}
	l.HolderUser, l.HolderClient = user.String, client.String
	l.AcquiredAt, l.HeartbeatAt, l.ExpiresAt = acq.Int64, hb.Int64, exp.Int64
	return l, nil
}

func (m *Manager) fence(ctx context.Context, tx *sql.Tx, driveID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE leases SET state='fenced' WHERE drive_id=?`, driveID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drives SET needs_check=1 WHERE id=?`, driveID)
	return err
}

// Current returns the lease row for a drive.
func (m *Manager) Current(ctx context.Context, driveID string) (*Lease, error) {
	var l *Lease
	err := m.db.Tx(ctx, func(tx *sql.Tx) (err error) { l, err = m.get(ctx, tx, driveID); return })
	return l, err
}

// Acquire grants the exclusive write lease.
func (m *Manager) Acquire(ctx context.Context, driveID, userID, clientID string) (*Grant, error) {
	var g *Grant
	var fencedErr bool
	err := m.db.Tx(ctx, func(tx *sql.Tx) error {
		l, err := m.get(ctx, tx, driveID)
		if err != nil {
			return err
		}
		now := m.Now()
		resumed := false
		switch l.State {
		case Fenced:
			return ErrFenced
		case Active:
			if l.ExpiresAt <= now.UnixMilli() {
				// Expired but never released: do NOT hand it to anyone.
				if err := m.fence(ctx, tx, driveID); err != nil {
					return err
				}
				fencedErr = true
				return nil
			}
			if l.HolderUser != userID || l.HolderClient != clientID {
				return ErrHeld
			}
			resumed = true
		}
		var epoch int64
		if err := tx.QueryRowContext(ctx, `SELECT epoch FROM drives WHERE id=?`, driveID).Scan(&epoch); err != nil {
			return err
		}
		epoch++
		exp := now.Add(m.TTL)
		if _, err := tx.ExecContext(ctx, `UPDATE drives SET epoch=? WHERE id=?`, epoch, driveID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE leases SET state='active',holder_user_id=?,holder_client=?,epoch=?,acquired_at=?,heartbeat_at=?,expires_at=? WHERE drive_id=?`,
			userID, clientID, epoch, now.UnixMilli(), now.UnixMilli(), exp.UnixMilli(), driveID); err != nil {
			return err
		}
		if resumed {
			if _, err := tx.ExecContext(ctx, `UPDATE drives SET needs_check=1 WHERE id=?`, driveID); err != nil {
				return err
			}
		}
		g = &Grant{Epoch: epoch, ExpiresAt: exp, Resumed: resumed}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if fencedErr {
		return nil, ErrFenced
	}
	return g, nil
}

// Heartbeat extends a lease. It fails with ErrStale if the epoch is not the current active one.
func (m *Manager) Heartbeat(ctx context.Context, driveID string, epoch int64) (time.Time, error) {
	var exp time.Time
	stale := false
	err := m.db.Tx(ctx, func(tx *sql.Tx) error {
		l, err := m.get(ctx, tx, driveID)
		if err != nil {
			return err
		}
		now := m.Now()
		if l.State != Active || l.Epoch != epoch {
			stale = true
			return nil
		}
		if l.ExpiresAt <= now.UnixMilli() {
			stale = true
			return m.fence(ctx, tx, driveID)
		}
		exp = now.Add(m.TTL)
		_, err = tx.ExecContext(ctx, `UPDATE leases SET heartbeat_at=?,expires_at=? WHERE drive_id=?`, now.UnixMilli(), exp.UnixMilli(), driveID)
		return err
	})
	if err != nil {
		return time.Time{}, err
	}
	if stale {
		return time.Time{}, ErrStale
	}
	return exp, nil
}

// Release ends a lease. A clean release returns the drive to Free. An unclean
// release (client lost, forced disconnect) fences it and flags it for a check.
func (m *Manager) Release(ctx context.Context, driveID string, epoch int64, clean bool) error {
	stale := false
	err := m.db.Tx(ctx, func(tx *sql.Tx) error {
		l, err := m.get(ctx, tx, driveID)
		if err != nil {
			return err
		}
		if l.State != Active || l.Epoch != epoch {
			stale = true
			return nil
		}
		if !clean {
			return m.fence(ctx, tx, driveID)
		}
		_, err = tx.ExecContext(ctx, `UPDATE leases SET state='free',holder_user_id=NULL,holder_client=NULL,acquired_at=NULL,heartbeat_at=NULL,expires_at=NULL WHERE drive_id=?`, driveID)
		return err
	})
	if err != nil {
		return err
	}
	if stale {
		return ErrStale
	}
	return nil
}

// Valid reports whether (driveID, epoch) is the current, unexpired active lease.
func (m *Manager) Valid(ctx context.Context, driveID string, epoch int64) bool {
	l, err := m.Current(ctx, driveID)
	return err == nil && l.State == Active && l.Epoch == epoch && l.ExpiresAt > m.Now().UnixMilli()
}

// Recover is the explicit administrative action that clears a fenced (or stuck active)
// lease. The drive stays flagged needs_check until a check/clean session clears it.
func (m *Manager) Recover(ctx context.Context, driveID string) (*Lease, error) {
	var prev *Lease
	err := m.db.Tx(ctx, func(tx *sql.Tx) error {
		l, err := m.get(ctx, tx, driveID)
		if err != nil {
			return err
		}
		prev = l
		if l.State == Free {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE leases SET state='free',holder_user_id=NULL,holder_client=NULL,acquired_at=NULL,heartbeat_at=NULL,expires_at=NULL WHERE drive_id=?`, driveID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE drives SET needs_check=1 WHERE id=?`, driveID)
		return err
	})
	return prev, err
}

// Sweep fences every active lease whose expiry has passed and returns them so the
// caller can tear down the matching data-plane connections.
func (m *Manager) Sweep(ctx context.Context) ([]Fence, error) {
	var out []Fence
	err := m.db.Tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT drive_id,epoch FROM leases WHERE state='active' AND expires_at<=?`, m.Now().UnixMilli())
		if err != nil {
			return err
		}
		for rows.Next() {
			var f Fence
			if err := rows.Scan(&f.DriveID, &f.Epoch); err != nil {
				rows.Close()
				return err
			}
			out = append(out, f)
		}
		rows.Close()
		for _, f := range out {
			if err := m.fence(ctx, tx, f.DriveID); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	return out, err
}
