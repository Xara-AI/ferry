package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// Command is one entry of an ordered command list (build, before, after).
type Command struct {
	Name    string
	Run     string
	Timeout time.Duration // 0 = the runner's default
}

// Project is one git repo plus everything ferry needs to fetch and build it.
type Project struct {
	ID               int64
	Name             string
	RepoURL          string
	DeployKeyPrivate []byte // OpenSSH PEM; never leaves ferry
	DeployKeyPublic  string // authorized_keys format
	WebhookSecret    string // write-only through the API
	BuildCommands    []Command
	BuildOutputPaths []string
	BuildImage       string // container image for isolated builds, "" = the configured default
	Paused           bool   // no new deployments; queued ones fail at the queue
	PausedReason     string // shown to whoever is refused
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

const projectCols = `id, name, repo_url, deploy_key_private, deploy_key_public, webhook_secret,
	build_output_paths, build_image, paused, paused_reason, created_at, updated_at`

func scanProject(sc interface{ Scan(...any) error }) (*Project, error) {
	var (
		p                Project
		outputs          string
		paused           int
		created, updated sql.NullString
	)
	if err := sc.Scan(&p.ID, &p.Name, &p.RepoURL, &p.DeployKeyPrivate, &p.DeployKeyPublic, &p.WebhookSecret,
		&outputs, &p.BuildImage, &paused, &p.PausedReason, &created, &updated); err != nil {
		return nil, mapErr(err)
	}
	p.BuildOutputPaths = decodeList(outputs)
	p.Paused = paused != 0
	p.CreatedAt, p.UpdatedAt = parseTime(created), parseTime(updated)
	return &p, nil
}

// CreateProject inserts p and sets its ID and timestamps.
func (s *Store) CreateProject(ctx context.Context, p *Project) error {
	t := now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO projects (name, repo_url, deploy_key_private, deploy_key_public,
			webhook_secret, build_output_paths, build_image, paused, paused_reason, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.Name, p.RepoURL, p.DeployKeyPrivate, p.DeployKeyPublic, p.WebhookSecret,
			encodeList(p.BuildOutputPaths), p.BuildImage, boolInt(p.Paused), p.PausedReason, fmtTime(t), fmtTime(t))
		if err != nil {
			return mapErr(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := replaceCommands(ctx, tx, "build", id, 0, p.BuildCommands); err != nil {
			return err
		}
		p.ID, p.CreatedAt, p.UpdatedAt = id, t, t
		return nil
	})
}

// GetProject looks a project up by name.
func (s *Store) GetProject(ctx context.Context, name string) (*Project, error) {
	return s.getProject(ctx, `name = ?`, name)
}

// GetProjectByID looks a project up by ID.
func (s *Store) GetProjectByID(ctx context.Context, id int64) (*Project, error) {
	return s.getProject(ctx, `id = ?`, id)
}

func (s *Store) getProject(ctx context.Context, where string, arg any) (*Project, error) {
	p, err := scanProject(s.db.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects WHERE `+where, arg))
	if err != nil {
		return nil, err
	}
	if p.BuildCommands, err = s.listCommands(ctx, "build", p.ID, 0); err != nil {
		return nil, err
	}
	return p, nil
}

// ListProjects returns all projects ordered by name.
func (s *Store) ListProjects(ctx context.Context) ([]*Project, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+projectCols+` FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []*Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range out {
		if p.BuildCommands, err = s.listCommands(ctx, "build", p.ID, 0); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// UpdateProject writes every mutable field of p (looked up by ID),
// including its build command list, which is replaced as a whole.
func (s *Store) UpdateProject(ctx context.Context, p *Project) error {
	t := now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		err := rowsAffected(tx.ExecContext(ctx, `UPDATE projects SET name = ?, repo_url = ?, deploy_key_private = ?,
			deploy_key_public = ?, webhook_secret = ?, build_output_paths = ?, build_image = ?, paused = ?,
			paused_reason = ?, updated_at = ? WHERE id = ?`,
			p.Name, p.RepoURL, p.DeployKeyPrivate, p.DeployKeyPublic, p.WebhookSecret,
			encodeList(p.BuildOutputPaths), p.BuildImage, boolInt(p.Paused), p.PausedReason, fmtTime(t), p.ID))
		if err != nil {
			return err
		}
		if err := replaceCommands(ctx, tx, "build", p.ID, 0, p.BuildCommands); err != nil {
			return err
		}
		p.UpdatedAt = t
		return nil
	})
}

// DeleteProject removes a project and, by cascade, its servers, commands,
// notifications and deployment history.
func (s *Store) DeleteProject(ctx context.Context, id int64) error {
	return rowsAffected(s.db.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id))
}

func encodeList(l []string) string {
	if l == nil {
		l = []string{}
	}
	b, _ := json.Marshal(l)
	return string(b)
}

func decodeList(s string) []string {
	var l []string
	if err := json.Unmarshal([]byte(s), &l); err != nil || l == nil {
		return []string{}
	}
	return l
}
