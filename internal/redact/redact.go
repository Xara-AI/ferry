// Package redact masks secret values in a stream before it reaches a
// deployment log.
//
// The writer holds back only the last len(longest secret)-1 bytes of what
// it has seen, which is exactly enough to catch a secret split across two
// writes while keeping live log tailing responsive.
package redact

import (
	"bytes"
	"io"
	"sort"
	"sync"
)

// Mask replaces every secret occurrence.
const Mask = "****"

// MinLength is the shortest value treated as a secret. Shorter values
// would mask ordinary words all over the log.
const MinLength = 6

// Writer masks secrets in everything written through it. It is safe for
// concurrent use. Call Flush (or Close) to emit the held-back tail.
type Writer struct {
	mu      sync.Mutex
	w       io.Writer
	secrets [][]byte
	hold    int
	buf     []byte
}

// NewWriter wraps w. Secrets shorter than MinLength, blanks and duplicates
// are dropped.
func NewWriter(w io.Writer, secrets []string) *Writer {
	seen := map[string]bool{}
	var list [][]byte
	maxLen := 0
	for _, s := range secrets {
		if len(s) < MinLength || seen[s] {
			continue
		}
		seen[s] = true
		list = append(list, []byte(s))
		if len(s) > maxLen {
			maxLen = len(s)
		}
	}
	// Longest first, so a secret containing another is masked whole.
	sort.Slice(list, func(i, j int) bool { return len(list[i]) > len(list[j]) })
	hold := 0
	if maxLen > 0 {
		hold = maxLen - 1
	}
	return &Writer{w: w, secrets: list, hold: hold}
}

// Write masks and forwards p, holding back a short tail. It always reports
// len(p) on success.
func (r *Writer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.secrets) == 0 {
		return r.w.Write(p)
	}
	r.buf = append(r.buf, p...)
	r.buf = r.mask(r.buf)
	if len(r.buf) <= r.hold {
		return len(p), nil
	}
	cut := len(r.buf) - r.hold
	if _, err := r.w.Write(r.buf[:cut]); err != nil {
		return 0, err
	}
	r.buf = append(r.buf[:0], r.buf[cut:]...)
	return len(p), nil
}

// Flush emits the held-back tail.
func (r *Writer) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) == 0 {
		return nil
	}
	_, err := r.w.Write(r.mask(r.buf))
	r.buf = r.buf[:0]
	return err
}

// Close flushes. It does not close the underlying writer.
func (r *Writer) Close() error { return r.Flush() }

func (r *Writer) mask(b []byte) []byte {
	for _, s := range r.secrets {
		if bytes.Contains(b, s) {
			b = bytes.ReplaceAll(b, s, []byte(Mask))
		}
	}
	return b
}

// String masks secrets in a single string (for error messages that are
// stored outside the log).
func String(s string, secrets []string) string {
	var b bytes.Buffer
	w := NewWriter(&b, secrets)
	_, _ = w.Write([]byte(s))
	_ = w.Flush()
	return b.String()
}
