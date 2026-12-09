package gitrepo

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Excluder matches paths (relative to the shipped root, "/"-separated)
// against a server's exclude patterns. An excluded path is never uploaded
// and never deleted.
//
// Pattern rules, deliberately small:
//
//   - "dir/" (trailing slash): the directory dir at the root and
//     everything under it.
//   - no "/" at all ("*.log", ".env"): matches the file or directory name
//     at any depth, and everything under a matched directory.
//   - contains "/" ("config/secrets.php", "var/*/cache"): anchored at the
//     root; matches that path and everything under it.
//   - "*" and "?" never cross a "/"; "**" does. A leading "/" is ignored.
type Excluder struct {
	rules []rule
}

type rule struct {
	re       *regexp.Regexp
	basename bool
}

// NewExcluder compiles patterns. Empty or blank patterns are ignored.
func NewExcluder(patterns []string) (*Excluder, error) {
	ex := &Excluder{}
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		dirOnly := strings.HasSuffix(p, "/")
		p = strings.Trim(p, "/")
		if p == "" {
			return nil, fmt.Errorf("exclude pattern %q matches everything", raw)
		}
		basename := !dirOnly && !strings.Contains(p, "/")
		re, err := globRegexp(p)
		if err != nil {
			return nil, fmt.Errorf("exclude pattern %q: %w", raw, err)
		}
		ex.rules = append(ex.rules, rule{re: re, basename: basename})
	}
	return ex, nil
}

// Excluded reports whether p is excluded. A nil Excluder excludes nothing.
func (ex *Excluder) Excluded(p string) bool {
	if ex == nil {
		return false
	}
	p = strings.Trim(path.Clean("/"+p), "/")
	segs := strings.Split(p, "/")
	for _, r := range ex.rules {
		if r.basename {
			for _, s := range segs {
				if r.re.MatchString(s) {
					return true
				}
			}
			continue
		}
		// Anchored: the pattern may match the whole path or any leading
		// directory of it.
		for i := 1; i <= len(segs); i++ {
			if r.re.MatchString(strings.Join(segs[:i], "/")) {
				return true
			}
		}
	}
	return false
}

func globRegexp(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				if i+1 < len(p) && p[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?") // "**/" = zero or more directories
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
