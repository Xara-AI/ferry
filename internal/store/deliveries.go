package store

import (
	"context"
	"database/sql"
	"time"
)

// Delivery statuses.
const (
	DeliveryPending   = "pending"
	DeliveryDelivered = "delivered"
	DeliveryFailed    = "failed"
)

// Delivery is one notification event bound for one webhook, sent by the
// background worker and retried until it succeeds or gives up.
type Delivery struct {
	ID             int64
	UID            string // X-Ferry-Delivery
	NotificationID int64
	DeploymentID   int64
	Event          string
	Payload        []byte // the exact request body
	Status         string
	Attempts       int
	NextAttemptAt  time.Time // zero unless pending
	LastStatus     int       // last HTTP status, 0 = none
	LastError      string
	DeliveredAt    time.Time
	CreatedAt      time.Time
}

const deliveryCols = `id, uid, notification_id, deployment_id, event, status, attempts, next_attempt_at,
	last_status, last_error, delivered_at, created_at`

func scanDelivery(sc interface{ Scan(...any) error }, payload *[]byte) (*Delivery, error) {
	var (
		d                        Delivery
		next, delivered, created sql.NullString
	)
	dest := []any{&d.ID, &d.UID, &d.NotificationID, &d.DeploymentID, &d.Event, &d.Status, &d.Attempts, &next,
		&d.LastStatus, &d.LastError, &delivered, &created}
	if payload != nil {
		dest = append(dest, payload)
	}
	if err := sc.Scan(dest...); err != nil {
		return nil, mapErr(err)
	}
	d.NextAttemptAt, d.DeliveredAt, d.CreatedAt = parseTime(next), parseTime(delivered), parseTime(created)
	return &d, nil
}

// CreateDelivery inserts d as pending, due at d.NextAttemptAt (now when
// zero), and sets its ID, status and CreatedAt.
func (s *Store) CreateDelivery(ctx context.Context, d *Delivery) error {
	t := now()
	if d.NextAttemptAt.IsZero() {
		d.NextAttemptAt = t
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO deliveries (uid, notification_id, deployment_id, event, payload,
		status, next_attempt_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		d.UID, d.NotificationID, d.DeploymentID, d.Event, d.Payload, DeliveryPending, sortableTime(d.NextAttemptAt), sortableTime(t))
	if err != nil {
		return mapErr(err)
	}
	if d.ID, err = res.LastInsertId(); err != nil {
		return err
	}
	d.Status, d.CreatedAt = DeliveryPending, t
	return nil
}

// GetDelivery returns one delivery, payload included.
func (s *Store) GetDelivery(ctx context.Context, id int64) (*Delivery, error) {
	var payload []byte
	d, err := scanDelivery(s.db.QueryRowContext(ctx, `SELECT `+deliveryCols+`, payload FROM deliveries WHERE id = ?`, id), &payload)
	if err != nil {
		return nil, err
	}
	d.Payload = payload
	return d, nil
}

// DueDeliveries returns up to limit pending deliveries due at or before
// t, payload included, the most overdue first.
func (s *Store) DueDeliveries(ctx context.Context, t time.Time, limit int) ([]*Delivery, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deliveryCols+`, payload FROM deliveries
		WHERE status = ? AND next_attempt_at <= ? ORDER BY next_attempt_at, id LIMIT ?`,
		DeliveryPending, sortableTime(t), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Delivery
	for rows.Next() {
		var payload []byte
		d, err := scanDelivery(rows, &payload)
		if err != nil {
			return nil, err
		}
		d.Payload = payload
		out = append(out, d)
	}
	return out, rows.Err()
}

// NextDeliveryAt returns when the earliest pending delivery is due, and
// false when nothing is pending.
func (s *Store) NextDeliveryAt(ctx context.Context) (time.Time, bool, error) {
	var next sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT MIN(next_attempt_at) FROM deliveries WHERE status = ?`, DeliveryPending).Scan(&next)
	if err != nil {
		return time.Time{}, false, err
	}
	t := parseTime(next)
	return t, !t.IsZero(), nil
}

// UpdateDelivery writes the outcome fields of d: status, attempts, next
// attempt, last HTTP status and error, delivered time.
func (s *Store) UpdateDelivery(ctx context.Context, d *Delivery) error {
	return rowsAffected(s.db.ExecContext(ctx, `UPDATE deliveries SET status = ?, attempts = ?, next_attempt_at = ?,
		last_status = ?, last_error = ?, delivered_at = ? WHERE id = ?`,
		d.Status, d.Attempts, nullSortableTime(d.NextAttemptAt), d.LastStatus, d.LastError, nullTime(d.DeliveredAt), d.ID))
}

// ListDeliveries returns a notification's deliveries newest first, without
// payloads. before (0 = none) is the paging cursor; limit defaults to 50.
func (s *Store) ListDeliveries(ctx context.Context, notificationID, before int64, limit int) ([]*Delivery, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT ` + deliveryCols + ` FROM deliveries WHERE notification_id = ?`
	args := []any{notificationID}
	if before != 0 {
		q, args = q+` AND id < ?`, append(args, before)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*Delivery{}
	for rows.Next() {
		d, err := scanDelivery(rows, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PruneDeliveries deletes delivered deliveries created before t and
// returns how many went.
func (s *Store) PruneDeliveries(ctx context.Context, t time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM deliveries WHERE status = ? AND created_at < ?`,
		DeliveryDelivered, sortableTime(t))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
