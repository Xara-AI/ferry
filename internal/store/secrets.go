package store

import (
	"context"
	"net/url"
	"strings"
)

// SecretValues returns every stored secret value that could show up in
// command output and must be masked in logs: project webhook secrets,
// notification URLs (and the token part of each, which is what usually
// gets printed on its own), notification signing secrets, and passwords
// embedded in repo URLs.
func (s *Store) SecretValues(ctx context.Context) ([]string, error) {
	var out []string
	rows, err := s.db.QueryContext(ctx, `SELECT webhook_secret, repo_url FROM projects`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var secret, repo string
		if err := rows.Scan(&secret, &repo); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, secret)
		if u, err := url.Parse(repo); err == nil && u.User != nil {
			if pw, ok := u.User.Password(); ok {
				out = append(out, pw)
			} else {
				out = append(out, u.User.Username())
			}
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT url, secret FROM notifications`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var u, secret string
		if err := rows.Scan(&u, &secret); err != nil {
			return nil, err
		}
		out = append(out, u)
		if secret != "" {
			out = append(out, secret)
		}
		if parsed, err := url.Parse(u); err == nil {
			segs := strings.Split(strings.Trim(parsed.Path, "/"), "/")
			if last := segs[len(segs)-1]; len(last) >= 16 {
				out = append(out, last)
			}
			if parsed.RawQuery != "" {
				out = append(out, parsed.RawQuery)
			}
		}
	}
	return out, rows.Err()
}
