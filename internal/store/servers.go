package store

import (
	"context"
	"database/sql"
	"time"
)

// Transfer strategies. Only incremental exists in v1; the column exists
// from day one so adding "atomic" later is not a breaking change.
const (
	TransferIncremental = "incremental"
)

// Transfer modes: how a transfer ships its uploads.
const (
	TransferModeAuto    = "auto"    // one archive when the upload count reaches the threshold
	TransferModeFiles   = "files"   // always one SFTP upload per file
	TransferModeArchive = "archive" // always one archive when there is anything to upload
)

// ArchiveProbe is the cached answer to "can this server extract a
// tar.gz?", valid only for the user@host:port in Target.
type ArchiveProbe struct {
	Target    string
	OK        bool
	Detail    string // why not, when !OK
	CheckedAt time.Time
}

// DefaultLocale is exported to LC_ALL and LANG for remote commands unless a
// server overrides it.
const DefaultLocale = "C.UTF-8"

// Server is one SSH deploy target of a project.
type Server struct {
	ID            int64
	ProjectID     int64
	Name          string
	Host          string
	Port          int
	User          string
	SSHKeyPrivate []byte // OpenSSH PEM; never leaves ferry
	SSHKeyPublic  string // authorized_keys format

	// HostKey is the confirmed host key (authorized_keys format), "" until
	// an operator confirms one. HostKeySeen is the last key the server
	// presented that is not the confirmed one: pending confirmation on a
	// new server, or a changed key on a known one.
	HostKey       string
	HostKeySeen   string
	HostKeySeenAt time.Time

	RemotePath       string
	Branch           string
	AutoDeploy       bool
	Subdirectory     string
	ExcludePatterns  []string
	BeforeCommands   []Command
	AfterCommands    []Command
	CurrentRevision  string
	TransferStrategy string
	TransferMode     string       // TransferMode*; "" reads as auto
	Locale           string       // "" = do not set LC_ALL/LANG
	ArchiveProbe     ArchiveProbe // written only by SetArchiveProbe

	CreatedAt time.Time
	UpdatedAt time.Time
}

const serverCols = `id, project_id, name, host, port, username, ssh_key_private, ssh_key_public,
	host_key, host_key_seen, host_key_seen_at, remote_path, branch, auto_deploy, subdirectory,
	exclude_patterns, current_revision, transfer_strategy, locale, created_at, updated_at, transfer_mode,
	archive_probe_target, archive_probe_ok, archive_probe_detail, archive_probe_at`

func scanServer(sc interface{ Scan(...any) error }) (*Server, error) {
	var (
		v                       Server
		seenAt, created, update sql.NullString
		auto, probeOK           int
		probeAt                 sql.NullString
		excludes                string
	)
	if err := sc.Scan(&v.ID, &v.ProjectID, &v.Name, &v.Host, &v.Port, &v.User, &v.SSHKeyPrivate, &v.SSHKeyPublic,
		&v.HostKey, &v.HostKeySeen, &seenAt, &v.RemotePath, &v.Branch, &auto, &v.Subdirectory,
		&excludes, &v.CurrentRevision, &v.TransferStrategy, &v.Locale, &created, &update, &v.TransferMode,
		&v.ArchiveProbe.Target, &probeOK, &v.ArchiveProbe.Detail, &probeAt); err != nil {
		return nil, mapErr(err)
	}
	v.AutoDeploy = auto != 0
	v.ArchiveProbe.OK, v.ArchiveProbe.CheckedAt = probeOK != 0, parseTime(probeAt)
	v.ExcludePatterns = decodeList(excludes)
	v.HostKeySeenAt, v.CreatedAt, v.UpdatedAt = parseTime(seenAt), parseTime(created), parseTime(update)
	return &v, nil
}

func (s *Store) loadServerCommands(ctx context.Context, v *Server) error {
	var err error
	if v.BeforeCommands, err = s.listCommands(ctx, "before", 0, v.ID); err != nil {
		return err
	}
	v.AfterCommands, err = s.listCommands(ctx, "after", 0, v.ID)
	return err
}

// CreateServer inserts v and sets its ID and timestamps. Port 0 becomes 22
// and an empty TransferStrategy becomes incremental.
func (s *Store) CreateServer(ctx context.Context, v *Server) error {
	if v.Port == 0 {
		v.Port = 22
	}
	if v.TransferStrategy == "" {
		v.TransferStrategy = TransferIncremental
	}
	if v.TransferMode == "" {
		v.TransferMode = TransferModeAuto
	}
	t := now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO servers (project_id, name, host, port, username, ssh_key_private,
			ssh_key_public, host_key, host_key_seen, host_key_seen_at, remote_path, branch, auto_deploy, subdirectory,
			exclude_patterns, current_revision, transfer_strategy, locale, created_at, updated_at, transfer_mode)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			v.ProjectID, v.Name, v.Host, v.Port, v.User, v.SSHKeyPrivate, v.SSHKeyPublic,
			v.HostKey, v.HostKeySeen, nullTime(v.HostKeySeenAt), v.RemotePath, v.Branch, boolInt(v.AutoDeploy),
			v.Subdirectory, encodeList(v.ExcludePatterns), v.CurrentRevision, v.TransferStrategy, v.Locale,
			fmtTime(t), fmtTime(t), v.TransferMode)
		if err != nil {
			return mapErr(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := replaceCommands(ctx, tx, "before", 0, id, v.BeforeCommands); err != nil {
			return err
		}
		if err := replaceCommands(ctx, tx, "after", 0, id, v.AfterCommands); err != nil {
			return err
		}
		v.ID, v.CreatedAt, v.UpdatedAt = id, t, t
		return nil
	})
}

// GetServer looks a server up by project ID and name.
func (s *Store) GetServer(ctx context.Context, projectID int64, name string) (*Server, error) {
	return s.getServer(ctx, `project_id = ? AND name = ?`, projectID, name)
}

// GetServerByID looks a server up by ID.
func (s *Store) GetServerByID(ctx context.Context, id int64) (*Server, error) {
	return s.getServer(ctx, `id = ?`, id)
}

func (s *Store) getServer(ctx context.Context, where string, args ...any) (*Server, error) {
	v, err := scanServer(s.db.QueryRowContext(ctx, `SELECT `+serverCols+` FROM servers WHERE `+where, args...))
	if err != nil {
		return nil, err
	}
	if err := s.loadServerCommands(ctx, v); err != nil {
		return nil, err
	}
	return v, nil
}

// ListServers returns the servers of one project ordered by name.
func (s *Store) ListServers(ctx context.Context, projectID int64) ([]*Server, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+serverCols+` FROM servers WHERE project_id = ? ORDER BY name`, projectID)
	if err != nil {
		return nil, err
	}
	var out []*Server
	for rows.Next() {
		v, err := scanServer(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, v := range out {
		if err := s.loadServerCommands(ctx, v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// UpdateServer writes every mutable field of v (looked up by ID),
// including its before/after command lists, each replaced as a whole.
func (s *Store) UpdateServer(ctx context.Context, v *Server) error {
	t := now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		err := rowsAffected(tx.ExecContext(ctx, `UPDATE servers SET name = ?, host = ?, port = ?, username = ?,
			ssh_key_private = ?, ssh_key_public = ?, host_key = ?, host_key_seen = ?, host_key_seen_at = ?,
			remote_path = ?, branch = ?, auto_deploy = ?, subdirectory = ?, exclude_patterns = ?,
			current_revision = ?, transfer_strategy = ?, locale = ?, transfer_mode = ?, updated_at = ? WHERE id = ?`,
			v.Name, v.Host, v.Port, v.User, v.SSHKeyPrivate, v.SSHKeyPublic, v.HostKey, v.HostKeySeen,
			nullTime(v.HostKeySeenAt), v.RemotePath, v.Branch, boolInt(v.AutoDeploy), v.Subdirectory,
			encodeList(v.ExcludePatterns), v.CurrentRevision, v.TransferStrategy, v.Locale, v.TransferMode, fmtTime(t), v.ID))
		if err != nil {
			return err
		}
		if err := replaceCommands(ctx, tx, "before", 0, v.ID, v.BeforeCommands); err != nil {
			return err
		}
		if err := replaceCommands(ctx, tx, "after", 0, v.ID, v.AfterCommands); err != nil {
			return err
		}
		v.UpdatedAt = t
		return nil
	})
}

// SetHostKeySeen records a host key the server presented that is not the
// confirmed one, without touching anything else.
func (s *Store) SetHostKeySeen(ctx context.Context, serverID int64, key string) error {
	return rowsAffected(s.db.ExecContext(ctx, `UPDATE servers SET host_key_seen = ?, host_key_seen_at = ? WHERE id = ?`,
		key, nullTime(now()), serverID))
}

// ConfirmHostKey makes key the confirmed host key and clears the pending one.
func (s *Store) ConfirmHostKey(ctx context.Context, serverID int64, key string) error {
	return rowsAffected(s.db.ExecContext(ctx, `UPDATE servers SET host_key = ?, host_key_seen = '', host_key_seen_at = NULL,
		updated_at = ? WHERE id = ?`, key, fmtTime(now()), serverID))
}

// SetCurrentRevision records the commit a server is now on. Called only
// after a successful deploy (or by an operator editing it by hand).
func (s *Store) SetCurrentRevision(ctx context.Context, serverID int64, rev string) error {
	return rowsAffected(s.db.ExecContext(ctx, `UPDATE servers SET current_revision = ?, updated_at = ? WHERE id = ?`,
		rev, fmtTime(now()), serverID))
}

// SetArchiveProbe caches the result of an archive capability probe.
func (s *Store) SetArchiveProbe(ctx context.Context, serverID int64, p ArchiveProbe) error {
	return rowsAffected(s.db.ExecContext(ctx, `UPDATE servers SET archive_probe_target = ?, archive_probe_ok = ?,
		archive_probe_detail = ?, archive_probe_at = ? WHERE id = ?`,
		p.Target, boolInt(p.OK), p.Detail, nullTime(p.CheckedAt), serverID))
}

// DeleteServer removes a server and, by cascade, its commands and
// deployment history.
func (s *Store) DeleteServer(ctx context.Context, id int64) error {
	return rowsAffected(s.db.ExecContext(ctx, `DELETE FROM servers WHERE id = ?`, id))
}

// ListAutoDeployServers returns the servers of a project that track branch
// and have auto-deploy on.
func (s *Store) ListAutoDeployServers(ctx context.Context, projectID int64, branch string) ([]*Server, error) {
	all, err := s.ListServers(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var out []*Server
	for _, v := range all {
		if v.AutoDeploy && v.Branch == branch {
			out = append(out, v)
		}
	}
	return out, nil
}
