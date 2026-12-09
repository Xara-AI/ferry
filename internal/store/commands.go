package store

import (
	"context"
	"database/sql"
	"time"
)

// replaceCommands swaps the whole command list of one kind for one owner.
// Build lists belong to a project (serverID 0); before/after lists belong
// to a server (projectID 0).
func replaceCommands(ctx context.Context, tx *sql.Tx, kind string, projectID, serverID int64, cmds []Command) error {
	owner, id := ownerOf(projectID, serverID)
	if _, err := tx.ExecContext(ctx, `DELETE FROM commands WHERE kind = ? AND `+owner+` = ?`, kind, id); err != nil {
		return err
	}
	for i, c := range cmds {
		if _, err := tx.ExecContext(ctx, `INSERT INTO commands (project_id, server_id, kind, position, name, run, timeout_seconds)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			nullID(projectID), nullID(serverID), kind, i, c.Name, c.Run, int64(c.Timeout/time.Second)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) listCommands(ctx context.Context, kind string, projectID, serverID int64) ([]Command, error) {
	owner, id := ownerOf(projectID, serverID)
	rows, err := s.db.QueryContext(ctx, `SELECT name, run, timeout_seconds FROM commands
		WHERE kind = ? AND `+owner+` = ? ORDER BY position`, kind, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Command{}
	for rows.Next() {
		var (
			c   Command
			sec int64
		)
		if err := rows.Scan(&c.Name, &c.Run, &sec); err != nil {
			return nil, err
		}
		c.Timeout = time.Duration(sec) * time.Second
		out = append(out, c)
	}
	return out, rows.Err()
}

func ownerOf(projectID, serverID int64) (column string, id int64) {
	if serverID != 0 {
		return "server_id", serverID
	}
	return "project_id", projectID
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}
