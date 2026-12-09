package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"time"
)

// Token scopes, each including the one before it.
const (
	ScopeRead    = "read"
	ScopeOperate = "operate"
	ScopeAdmin   = "admin"
)

// Token is a named API token. Only the SHA-256 of the token is stored.
type Token struct {
	ID         int64
	Name       string
	Scope      string
	CreatedAt  time.Time
	LastUsedAt time.Time
}

// HashToken returns the hex SHA-256 under which a token is stored. Tokens
// are long random strings, so a plain hash (no salt, no KDF) is enough and
// keeps lookups O(1).
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateToken stores a token by its hash.
func (s *Store) CreateToken(ctx context.Context, name, scope, hash string) (*Token, error) {
	t := now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO tokens (name, scope, hash, created_at) VALUES (?, ?, ?, ?)`,
		name, scope, hash, fmtTime(t))
	if err != nil {
		return nil, mapErr(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &Token{ID: id, Name: name, Scope: scope, CreatedAt: t}, nil
}

// ListTokens returns all tokens (never their hashes) ordered by name.
func (s *Store) ListTokens(ctx context.Context) ([]*Token, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, scope, created_at, last_used_at FROM tokens ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Token
	for rows.Next() {
		tok, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	return out, rows.Err()
}

// RevokeToken deletes a token by name.
func (s *Store) RevokeToken(ctx context.Context, name string) error {
	return rowsAffected(s.db.ExecContext(ctx, `DELETE FROM tokens WHERE name = ?`, name))
}

// LookupToken finds a token by hash and stamps its last use.
func (s *Store) LookupToken(ctx context.Context, hash string) (*Token, error) {
	tok, err := scanToken(s.db.QueryRowContext(ctx,
		`SELECT id, name, scope, created_at, last_used_at FROM tokens WHERE hash = ?`, hash))
	if err != nil {
		return nil, err
	}
	t := now()
	if _, err := s.db.ExecContext(ctx, `UPDATE tokens SET last_used_at = ? WHERE id = ?`, fmtTime(t), tok.ID); err != nil {
		return nil, err
	}
	tok.LastUsedAt = t
	return tok, nil
}

func scanToken(sc interface{ Scan(...any) error }) (*Token, error) {
	var (
		tok           Token
		created, used sql.NullString
	)
	if err := sc.Scan(&tok.ID, &tok.Name, &tok.Scope, &created, &used); err != nil {
		return nil, mapErr(err)
	}
	tok.CreatedAt, tok.LastUsedAt = parseTime(created), parseTime(used)
	return &tok, nil
}

// NewSecret returns a random URL-safe string with the given prefix, for API
// tokens ("ferry_") and webhook secrets.
func NewSecret(prefix string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}
