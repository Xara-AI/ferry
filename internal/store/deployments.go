package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// Deployment statuses. A cancelled deployment is recorded as failed, with
// Cancelled set.
const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

// Step statuses.
const (
	StepPending   = "pending"
	StepRunning   = "running"
	StepSucceeded = "succeeded"
	StepFailed    = "failed"
	StepSkipped   = "skipped"
)

// File actions.
const (
	ActionUpload = "upload"
	ActionDelete = "delete"
)

// Deployment is one pipeline run for one server.
type Deployment struct {
	ID            int64
	ProjectID     int64
	ServerID      int64
	ProjectName   string // filled on read
	ServerName    string // filled on read
	Status        string
	Trigger       string // manual | webhook
	TriggeredBy   string // who it is for: caller-supplied, else the token name, "github:<pusher>", ...
	Token         string // name of the API token that requested it ("" for webhooks)
	Revision      string // what was asked for: sha, branch or tag
	StartRevision string // server's revision when the deploy started ("" = first deploy)
	EndRevision   string // resolved commit sha being deployed
	FailedStep    string
	Error         string
	Cancelled     bool // cancel was requested; a cancelled deploy ends as failed
	// FullBuildUpload ignores the server's build manifest: every build
	// output is uploaded, and a fresh manifest written on success.
	FullBuildUpload bool
	QueuedAt        time.Time
	StartedAt       time.Time
	FinishedAt      time.Time
	Steps           []Step
}

// Finished reports whether the deployment has reached a final status.
func (d *Deployment) Finished() bool {
	return d.Status == StatusSucceeded || d.Status == StatusFailed
}

// Step is one stage of a deployment.
type Step struct {
	Position   int
	Name       string
	Status     string
	Message    string
	StartedAt  time.Time
	FinishedAt time.Time
}

// FileChange is one path a deployment uploaded or deleted.
type FileChange struct {
	Action string
	Path   string
}

const deploymentCols = `d.id, d.project_id, d.server_id, p.name, s.name, d.status, d.trigger, d.triggered_by,
	d.token, d.revision, d.start_revision, d.end_revision, d.failed_step, d.error, d.cancel_requested,
	d.queued_at, d.started_at, d.finished_at, d.full_build_upload`

const deploymentFrom = ` FROM deployments d JOIN projects p ON p.id = d.project_id JOIN servers s ON s.id = d.server_id`

func scanDeployment(sc interface{ Scan(...any) error }) (*Deployment, error) {
	var (
		d                         Deployment
		cancel, fullBuild         int
		queued, started, finished sql.NullString
	)
	if err := sc.Scan(&d.ID, &d.ProjectID, &d.ServerID, &d.ProjectName, &d.ServerName, &d.Status, &d.Trigger,
		&d.TriggeredBy, &d.Token, &d.Revision, &d.StartRevision, &d.EndRevision, &d.FailedStep, &d.Error, &cancel,
		&queued, &started, &finished, &fullBuild); err != nil {
		return nil, mapErr(err)
	}
	d.Cancelled, d.FullBuildUpload = cancel != 0, fullBuild != 0
	d.QueuedAt, d.StartedAt, d.FinishedAt = parseTime(queued), parseTime(started), parseTime(finished)
	return &d, nil
}

// CreateDeployment inserts a queued deployment with the given step names
// (all pending) and sets its ID, status and QueuedAt.
func (s *Store) CreateDeployment(ctx context.Context, d *Deployment, steps []string) error {
	t := now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO deployments (project_id, server_id, status, trigger, triggered_by,
			token, revision, start_revision, queued_at, full_build_upload) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ProjectID, d.ServerID, StatusQueued, d.Trigger, d.TriggeredBy, d.Token, d.Revision, d.StartRevision,
			fmtTime(t), boolInt(d.FullBuildUpload))
		if err != nil {
			return mapErr(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		d.Steps = d.Steps[:0]
		for i, name := range steps {
			if _, err := tx.ExecContext(ctx, `INSERT INTO deployment_steps (deployment_id, position, name, status)
				VALUES (?, ?, ?, ?)`, id, i, name, StepPending); err != nil {
				return err
			}
			d.Steps = append(d.Steps, Step{Position: i, Name: name, Status: StepPending})
		}
		d.ID, d.Status, d.QueuedAt = id, StatusQueued, t
		return nil
	})
}

// GetDeployment returns one deployment with its steps.
func (s *Store) GetDeployment(ctx context.Context, id int64) (*Deployment, error) {
	d, err := scanDeployment(s.db.QueryRowContext(ctx, `SELECT `+deploymentCols+deploymentFrom+` WHERE d.id = ?`, id))
	if err != nil {
		return nil, err
	}
	if d.Steps, err = s.listSteps(ctx, id); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Store) listSteps(ctx context.Context, id int64) ([]Step, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT position, name, status, message, started_at, finished_at
		FROM deployment_steps WHERE deployment_id = ? ORDER BY position`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Step{}
	for rows.Next() {
		var (
			st                Step
			started, finished sql.NullString
		)
		if err := rows.Scan(&st.Position, &st.Name, &st.Status, &st.Message, &started, &finished); err != nil {
			return nil, err
		}
		st.StartedAt, st.FinishedAt = parseTime(started), parseTime(finished)
		out = append(out, st)
	}
	return out, rows.Err()
}

// DeploymentFilter narrows ListDeployments. Zero values mean "any".
type DeploymentFilter struct {
	ProjectID int64
	ServerID  int64
	Status    string
	Before    int64 // only IDs lower than this (pagination cursor)
	Limit     int   // default 50
}

// ListDeployments returns deployments newest first, without steps.
func (s *Store) ListDeployments(ctx context.Context, f DeploymentFilter) ([]*Deployment, error) {
	var (
		where []string
		args  []any
	)
	if f.ProjectID != 0 {
		where, args = append(where, "d.project_id = ?"), append(args, f.ProjectID)
	}
	if f.ServerID != 0 {
		where, args = append(where, "d.server_id = ?"), append(args, f.ServerID)
	}
	if f.Status != "" {
		where, args = append(where, "d.status = ?"), append(args, f.Status)
	}
	if f.Before != 0 {
		where, args = append(where, "d.id < ?"), append(args, f.Before)
	}
	q := `SELECT ` + deploymentCols + deploymentFrom
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	q += ` ORDER BY d.id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*Deployment{}
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpdateDeployment writes the run-time fields of d: status, revisions,
// failed step, error and timestamps.
func (s *Store) UpdateDeployment(ctx context.Context, d *Deployment) error {
	return rowsAffected(s.db.ExecContext(ctx, `UPDATE deployments SET status = ?, start_revision = ?, end_revision = ?,
		failed_step = ?, error = ?, started_at = ?, finished_at = ? WHERE id = ?`,
		d.Status, d.StartRevision, d.EndRevision, d.FailedStep, d.Error,
		nullTime(d.StartedAt), nullTime(d.FinishedAt), d.ID))
}

// UpdateStep writes one step's status, message and timestamps.
func (s *Store) UpdateStep(ctx context.Context, deploymentID int64, st Step) error {
	return rowsAffected(s.db.ExecContext(ctx, `UPDATE deployment_steps SET status = ?, message = ?, started_at = ?,
		finished_at = ? WHERE deployment_id = ? AND position = ?`,
		st.Status, st.Message, nullTime(st.StartedAt), nullTime(st.FinishedAt), deploymentID, st.Position))
}

// RequestCancel flags an unfinished deployment for cancellation. It
// returns false if the deployment had already finished.
func (s *Store) RequestCancel(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE deployments SET cancel_requested = 1 WHERE id = ? AND status IN (?, ?)`,
		id, StatusQueued, StatusRunning)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		if _, err := s.GetDeployment(ctx, id); err != nil {
			return false, err
		}
		return false, nil
	}
	return true, nil
}

// CancelRequested reports whether cancellation was requested.
func (s *Store) CancelRequested(ctx context.Context, id int64) (bool, error) {
	var c int
	err := s.db.QueryRowContext(ctx, `SELECT cancel_requested FROM deployments WHERE id = ?`, id).Scan(&c)
	return c != 0, mapErr(err)
}

// AddFiles appends uploaded/deleted paths to a deployment's file list.
func (s *Store) AddFiles(ctx context.Context, deploymentID int64, files []FileChange) error {
	if len(files) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var next int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position) + 1, 0) FROM deployment_files
			WHERE deployment_id = ?`, deploymentID).Scan(&next); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO deployment_files (deployment_id, position, action, path)
			VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for i, f := range files {
			if _, err := stmt.ExecContext(ctx, deploymentID, next+i, f.Action, f.Path); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListFiles returns a deployment's uploaded/deleted paths in order.
func (s *Store) ListFiles(ctx context.Context, deploymentID int64) ([]FileChange, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT action, path FROM deployment_files WHERE deployment_id = ?
		ORDER BY position`, deploymentID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []FileChange{}
	for rows.Next() {
		var f FileChange
		if err := rows.Scan(&f.Action, &f.Path); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// PruneDeployments deletes the finished deployments of a server beyond the
// newest keep, and returns the deleted IDs so their log files can go too.
func (s *Store) PruneDeployments(ctx context.Context, serverID int64, keep int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM deployments WHERE server_id = ? AND status IN (?, ?)
		ORDER BY id DESC LIMIT -1 OFFSET ?`, serverID, StatusSucceeded, StatusFailed, keep)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM deployments WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// DeploymentIDsForServer returns every deployment ID of a server (used to
// remove log files before the server is deleted).
func (s *Store) DeploymentIDsForServer(ctx context.Context, serverID int64) ([]int64, error) {
	return s.ids(ctx, `SELECT id FROM deployments WHERE server_id = ?`, serverID)
}

// DeploymentIDsForProject returns every deployment ID of a project.
func (s *Store) DeploymentIDsForProject(ctx context.Context, projectID int64) ([]int64, error) {
	return s.ids(ctx, `SELECT id FROM deployments WHERE project_id = ?`, projectID)
}

// UnfinishedDeployments returns the deployments still queued or running,
// oldest first. At startup these are leftovers of a previous process.
func (s *Store) UnfinishedDeployments(ctx context.Context) ([]int64, error) {
	return s.ids(ctx, `SELECT id FROM deployments WHERE status IN (?, ?) ORDER BY id`, StatusQueued, StatusRunning)
}

func (s *Store) ids(ctx context.Context, q string, args ...any) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
