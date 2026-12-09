package gitrepo

import (
	"context"
	"fmt"
	"path"
	"strings"
)

// Change is one entry of git diff --name-status, with paths made relative
// to the shipped subdirectory.
type Change struct {
	Status  byte   // A, M, D, R, T, C
	Path    string // new path (or the deleted path for D)
	OldPath string // only for R and C
}

// Plan is the file-level work of an incremental transfer.
type Plan struct {
	Uploads []string
	Deletes []string
}

// Diff lists what changed between two commits under subdir (whole repo if
// subdir is ""), paths relative to subdir.
func (m *Mirror) Diff(ctx context.Context, from, to, subdir string) ([]Change, error) {
	args := []string{"diff", "--no-ext-diff", "--name-status", "-z", "-M", from, to, "--"}
	sub := cleanSubdir(subdir)
	if sub != "" {
		args = append(args, sub)
	}
	out, err := m.git(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	return parseNameStatus(string(out), sub)
}

func parseNameStatus(out, sub string) ([]Change, error) {
	fields := strings.Split(out, "\x00")
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	var changes []Change
	for i := 0; i < len(fields); {
		status := fields[i]
		if status == "" {
			return nil, fmt.Errorf("unexpected empty status in git diff output")
		}
		code := status[0]
		switch code {
		case 'R', 'C':
			if i+2 >= len(fields) {
				return nil, fmt.Errorf("truncated rename entry in git diff output")
			}
			oldp, oldOK := relTo(fields[i+1], sub)
			newp, newOK := relTo(fields[i+2], sub)
			i += 3
			switch {
			case oldOK && newOK:
				changes = append(changes, Change{Status: code, Path: newp, OldPath: oldp})
			case oldOK && code == 'R':
				changes = append(changes, Change{Status: 'D', Path: oldp})
			case newOK:
				changes = append(changes, Change{Status: 'A', Path: newp})
			}
		default:
			if i+1 >= len(fields) {
				return nil, fmt.Errorf("truncated entry in git diff output")
			}
			p, ok := relTo(fields[i+1], sub)
			i += 2
			if ok {
				changes = append(changes, Change{Status: code, Path: p})
			}
		}
	}
	return changes, nil
}

// PlanFromChanges turns diff entries into uploads and deletes, dropping
// excluded paths: A/M/T/C upload, D deletes, R deletes the old path and
// uploads the new one. A path both deleted and uploaded is only uploaded.
func PlanFromChanges(changes []Change, ex *Excluder) Plan {
	var p Plan
	uploading := map[string]bool{}
	for _, c := range changes {
		if c.Status != 'D' && !ex.Excluded(c.Path) {
			p.Uploads = append(p.Uploads, c.Path)
			uploading[c.Path] = true
		}
	}
	for _, c := range changes {
		var del string
		switch c.Status {
		case 'D':
			del = c.Path
		case 'R':
			del = c.OldPath
		default:
			continue
		}
		if !uploading[del] && !ex.Excluded(del) {
			p.Deletes = append(p.Deletes, del)
		}
	}
	return p
}

// ListTree lists every file (blobs, including symlinks; not submodules)
// of commit sha under subdir, relative to subdir.
func (m *Mirror) ListTree(ctx context.Context, sha, subdir string) ([]string, error) {
	args := []string{"ls-tree", "-r", "-z", "--full-tree", sha}
	sub := cleanSubdir(subdir)
	if sub != "" {
		args = append(args, "--", sub)
	}
	out, err := m.git(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range strings.Split(string(out), "\x00") {
		if entry == "" {
			continue
		}
		meta, p, ok := strings.Cut(entry, "\t")
		if !ok {
			return nil, fmt.Errorf("unexpected ls-tree entry %q", entry)
		}
		parts := strings.Fields(meta)
		if len(parts) < 2 || parts[1] != "blob" {
			continue
		}
		if rel, ok := relTo(p, sub); ok {
			files = append(files, rel)
		}
	}
	return files, nil
}

// cleanSubdir normalizes a repo subdirectory ("", ".", "/app/" -> "app").
func cleanSubdir(s string) string {
	s = strings.Trim(path.Clean("/"+strings.TrimSpace(s)), "/")
	if s == "." {
		return ""
	}
	return s
}

// relTo strips the subdir prefix from a repo path, reporting whether the
// path is inside subdir at all.
func relTo(p, sub string) (string, bool) {
	if sub == "" {
		return p, true
	}
	if rest, ok := strings.CutPrefix(p, sub+"/"); ok && rest != "" {
		return rest, true
	}
	return "", false
}
