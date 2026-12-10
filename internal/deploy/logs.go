package deploy

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func logDir(dataDir string) string   { return filepath.Join(dataDir, "logs") }
func workRoot(dataDir string) string { return filepath.Join(dataDir, "work") }

// LogPath returns the log file of a deployment.
func LogPath(dataDir string, id int64) string {
	return filepath.Join(logDir(dataDir), fmt.Sprintf("%d.log", id))
}

func openLog(dataDir string, id int64) (*os.File, error) {
	if err := os.MkdirAll(logDir(dataDir), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(LogPath(dataDir, id), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
}

// AppendLog writes a ferry-generated line (never command output, so it
// needs no redaction) to a deployment log, best effort.
func AppendLog(dataDir string, id int64, s string) {
	f, err := openLog(dataDir, id)
	if err != nil {
		return
	}
	_, _ = f.WriteString(s)
	_ = f.Close()
}

// ReadLog returns up to max bytes of a deployment log starting at offset,
// and the offset to ask for next. A missing log reads as empty.
func ReadLog(dataDir string, id, offset int64, max int) ([]byte, int64, error) {
	if offset < 0 {
		offset = 0
	}
	f, err := os.Open(LogPath(dataDir, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, offset, nil
	}
	if err != nil {
		return nil, offset, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, max)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, offset, err
	}
	return buf[:n], offset + int64(n), nil
}

// RemoveLogs deletes the log files of the given deployments.
func RemoveLogs(dataDir string, ids []int64) {
	for _, id := range ids {
		_ = os.Remove(LogPath(dataDir, id))
	}
}
