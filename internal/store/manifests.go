package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
)

// Kinds of build output file. Two entries are the same file only if kind,
// size and hash all match, so a mode change re-uploads too.
const (
	FileRegular    = "f" // uploaded with mode 0644
	FileExecutable = "x" // uploaded with mode 0755
	FileSymlink    = "l" // hash and size are of the link target
)

// ManifestFile is one build output file as shipped to a server.
type ManifestFile struct {
	Path string `json:"p"`
	Kind string `json:"k"`
	Size int64  `json:"s"`
	Hash string `json:"h"` // hex SHA-256; "" = unknown, never matches
}

// BuildManifest is what a server is believed to hold under the project's
// build output paths.
type BuildManifest struct {
	DeploymentID int64
	OutputPaths  []string // the project's build output paths when written
	Files        []ManifestFile
}

// GetBuildManifest returns the server's manifest, or ErrNotFound.
func (s *Store) GetBuildManifest(ctx context.Context, serverID int64) (*BuildManifest, error) {
	var (
		m     BuildManifest
		paths string
		blob  []byte
	)
	err := s.db.QueryRowContext(ctx, `SELECT deployment_id, output_paths, files FROM build_manifests
		WHERE server_id = ?`, serverID).Scan(&m.DeploymentID, &paths, &blob)
	if err != nil {
		return nil, mapErr(err)
	}
	m.OutputPaths = decodeList(paths)
	zr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &m.Files); err != nil {
		return nil, err
	}
	return &m, nil
}

// PutBuildManifest replaces the server's manifest.
func (s *Store) PutBuildManifest(ctx context.Context, serverID int64, m *BuildManifest) error {
	files := m.Files
	if files == nil {
		files = []ManifestFile{}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO build_manifests (server_id, deployment_id, output_paths, file_count,
		files, created_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (server_id) DO UPDATE SET deployment_id = excluded.deployment_id,
		output_paths = excluded.output_paths, file_count = excluded.file_count, files = excluded.files,
		created_at = excluded.created_at`,
		serverID, m.DeploymentID, encodeList(m.OutputPaths), len(files), buf.Bytes(), fmtTime(now()))
	return err
}

// DeleteBuildManifest forgets the server's manifest, so its next deploy
// uploads every build output. No manifest is not an error.
func (s *Store) DeleteBuildManifest(ctx context.Context, serverID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM build_manifests WHERE server_id = ?`, serverID)
	return err
}

// HasBuildManifest reports whether the server has a manifest, and how many
// files it lists.
func (s *Store) HasBuildManifest(ctx context.Context, serverID int64) (bool, int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT file_count FROM build_manifests WHERE server_id = ?`, serverID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	return err == nil, n, err
}
