package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/store"
)

// scanBuildOutputs lists every file under the build output paths
// (relative to root, the shipped subdirectory of the workspace), minus
// excluded paths, with size and SHA-256. A declared output path that does
// not exist is an error: the build did not produce what it promised.
func scanBuildOutputs(root string, outputs []string, ex *gitrepo.Excluder) (map[string]store.ManifestFile, error) {
	files := map[string]store.ManifestFile{}
	for _, out := range outputs {
		rel, err := cleanRelPath(out)
		if err != nil {
			return nil, fmt.Errorf("build output %q: %w", out, err)
		}
		top := filepath.Join(root, filepath.FromSlash(rel))
		err = filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			r, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			r = filepath.ToSlash(r)
			if d.IsDir() {
				return nil
			}
			if ex.Excluded(r) {
				return nil
			}
			f, err := hashFile(p, r, d)
			if err != nil {
				return err
			}
			files[r] = f
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("build output %q: %w", out, err)
		}
	}
	return files, nil
}

func hashFile(full, rel string, d fs.DirEntry) (store.ManifestFile, error) {
	info, err := d.Info()
	if err != nil {
		return store.ManifestFile{}, err
	}
	h := sha256.New()
	f := store.ManifestFile{Path: rel}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return f, err
		}
		_, _ = io.WriteString(h, target)
		f.Kind, f.Size = store.FileSymlink, int64(len(target))
	case info.Mode().IsRegular():
		src, err := os.Open(full)
		if err != nil {
			return f, err
		}
		n, err := io.Copy(h, src)
		_ = src.Close()
		if err != nil {
			return f, err
		}
		f.Kind, f.Size = store.FileRegular, n
		if info.Mode()&0o111 != 0 {
			f.Kind = store.FileExecutable
		}
	default:
		return f, fmt.Errorf("%s: not a regular file or symlink", rel)
	}
	f.Hash = hex.EncodeToString(h.Sum(nil))
	return f, nil
}

// buildPlan is the build output part of a transfer.
type buildPlan struct {
	Full       bool   // manifest not used: every output uploads, nothing is deleted
	FullReason string // why, when Full
	Uploads    []string
	Unchanged  int
	Deletes    []string
}

// planBuild compares freshly built outputs with the server's manifest
// (nil when the server has none or it must not be used). Paths that are
// excluded, or tracked by git in the deployed tree, are never deleted.
func planBuild(built map[string]store.ManifestFile, manifest *store.BuildManifest, fullReason string,
	ex *gitrepo.Excluder, tracked func(string) bool) buildPlan {
	var bp buildPlan
	if manifest == nil {
		bp.Full, bp.FullReason = true, fullReason
		for p := range built {
			bp.Uploads = append(bp.Uploads, p)
		}
		sort.Strings(bp.Uploads)
		return bp
	}
	old := make(map[string]store.ManifestFile, len(manifest.Files))
	for _, f := range manifest.Files {
		old[f.Path] = f
	}
	for p, f := range built {
		o, ok := old[p]
		if ok && o.Hash != "" && o.Hash == f.Hash && o.Size == f.Size && o.Kind == f.Kind {
			bp.Unchanged++
			continue
		}
		bp.Uploads = append(bp.Uploads, p)
	}
	for p := range old {
		if _, ok := built[p]; ok || ex.Excluded(p) || tracked(p) {
			continue
		}
		if _, err := cleanRelPath(p); err != nil {
			continue // never delete outside the root, whatever the manifest says
		}
		bp.Deletes = append(bp.Deletes, p)
	}
	sort.Strings(bp.Uploads)
	sort.Strings(bp.Deletes)
	return bp
}

// pendingManifest is what the server may hold while a transfer runs:
// every build path this deployment is about to upload or delete is marked
// unknown (empty hash), so a deploy that stops halfway, or fails after
// the transfer, never leaves a manifest that would skip a file the server
// does not have. Unknown entries never match, so they upload again; ones
// no longer built are deleted again (a file already gone is fine).
func pendingManifest(m *store.BuildManifest, touched []string) *store.BuildManifest {
	out := &store.BuildManifest{DeploymentID: m.DeploymentID, OutputPaths: m.OutputPaths}
	mark := make(map[string]bool, len(touched))
	for _, p := range touched {
		mark[p] = true
	}
	for _, f := range m.Files {
		if mark[f.Path] {
			f.Hash = ""
			delete(mark, f.Path)
		}
		out.Files = append(out.Files, f)
	}
	for p := range mark {
		out.Files = append(out.Files, store.ManifestFile{Path: p, Kind: store.FileRegular})
	}
	sort.Slice(out.Files, func(i, j int) bool { return out.Files[i].Path < out.Files[j].Path })
	return out
}

// manifestOf turns a scan into the manifest written after a success.
func manifestOf(deploymentID int64, outputs []string, built map[string]store.ManifestFile) *store.BuildManifest {
	m := &store.BuildManifest{DeploymentID: deploymentID, OutputPaths: normalizeOutputs(outputs)}
	for _, f := range built {
		m.Files = append(m.Files, f)
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	return m
}

// normalizeOutputs cleans and sorts build output paths so a manifest can
// be matched against the project's current list.
func normalizeOutputs(outputs []string) []string {
	out := make([]string, 0, len(outputs))
	for _, o := range outputs {
		if c, err := cleanRelPath(o); err == nil {
			out = append(out, c)
		} else {
			out = append(out, o)
		}
	}
	sort.Strings(out)
	return out
}

func sameOutputs(a, b []string) bool {
	a, b = normalizeOutputs(a), normalizeOutputs(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// cleanRelPath validates a relative "/"-separated path that must stay
// inside its root.
func cleanRelPath(p string) (string, error) {
	if p == "" || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path %q must be relative", p)
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q escapes the deploy root", p)
	}
	return c, nil
}
