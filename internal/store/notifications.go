package store

import (
	"context"
	"database/sql"
	"time"
)

// Notification is an outgoing webhook, global (ProjectID 0) or scoped to
// one project.
type Notification struct {
	ID        int64
	ProjectID int64 // 0 = global
	Name      string
	URL       string // write-only through the API
	Secret    string // signing secret, write-only through the API; "" = unsigned
	Format    string // generic | discord
	Events    []string
	Enabled   bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

const notificationCols = `id, COALESCE(project_id, 0), name, url, secret, format, events, enabled, created_at, updated_at`

func scanNotification(sc interface{ Scan(...any) error }) (*Notification, error) {
	var (
		n                Notification
		events           string
		enabled          int
		created, updated sql.NullString
	)
	if err := sc.Scan(&n.ID, &n.ProjectID, &n.Name, &n.URL, &n.Secret, &n.Format, &events, &enabled, &created, &updated); err != nil {
		return nil, mapErr(err)
	}
	n.Events = decodeList(events)
	n.Enabled = enabled != 0
	n.CreatedAt, n.UpdatedAt = parseTime(created), parseTime(updated)
	return &n, nil
}

// CreateNotification inserts n and sets its ID and timestamps.
func (s *Store) CreateNotification(ctx context.Context, n *Notification) error {
	t := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO notifications (project_id, name, url, secret, format, events,
		enabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nullID(n.ProjectID), n.Name, n.URL, n.Secret, n.Format, encodeList(n.Events), boolInt(n.Enabled), fmtTime(t), fmtTime(t))
	if err != nil {
		return mapErr(err)
	}
	if n.ID, err = res.LastInsertId(); err != nil {
		return err
	}
	n.CreatedAt, n.UpdatedAt = t, t
	return nil
}

// GetNotification looks a notification up by ID.
func (s *Store) GetNotification(ctx context.Context, id int64) (*Notification, error) {
	return scanNotification(s.db.QueryRowContext(ctx, `SELECT `+notificationCols+` FROM notifications WHERE id = ?`, id))
}

// ListNotifications returns every notification, global first.
func (s *Store) ListNotifications(ctx context.Context) ([]*Notification, error) {
	return s.queryNotifications(ctx, `SELECT `+notificationCols+` FROM notifications ORDER BY project_id IS NOT NULL, project_id, id`)
}

// NotificationsFor returns the enabled notifications that apply to a
// project: the global ones plus the project's own.
func (s *Store) NotificationsFor(ctx context.Context, projectID int64) ([]*Notification, error) {
	return s.queryNotifications(ctx, `SELECT `+notificationCols+` FROM notifications
		WHERE enabled = 1 AND (project_id IS NULL OR project_id = ?) ORDER BY id`, projectID)
}

func (s *Store) queryNotifications(ctx context.Context, q string, args ...any) ([]*Notification, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Notification
	for rows.Next() {
		n, err := scanNotification(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// UpdateNotification writes every mutable field of n (looked up by ID).
func (s *Store) UpdateNotification(ctx context.Context, n *Notification) error {
	t := now()
	if err := rowsAffected(s.db.ExecContext(ctx, `UPDATE notifications SET project_id = ?, name = ?, url = ?, secret = ?,
		format = ?, events = ?, enabled = ?, updated_at = ? WHERE id = ?`,
		nullID(n.ProjectID), n.Name, n.URL, n.Secret, n.Format, encodeList(n.Events), boolInt(n.Enabled), fmtTime(t), n.ID)); err != nil {
		return err
	}
	n.UpdatedAt = t
	return nil
}

// DeleteNotification removes a notification.
func (s *Store) DeleteNotification(ctx context.Context, id int64) error {
	return rowsAffected(s.db.ExecContext(ctx, `DELETE FROM notifications WHERE id = ?`, id))
}
