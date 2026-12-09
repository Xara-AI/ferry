package redact

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

func TestWriter_MasksAcrossWriteBoundaries(t *testing.T) {
	secret := "whsec_abcdef123456"
	input := "start " + secret + " middle " + secret + " end\n"
	// Feed the input one byte at a time: every split point is exercised.
	var out bytes.Buffer
	w := NewWriter(&out, []string{secret})
	for i := 0; i < len(input); i++ {
		if _, err := w.Write([]byte{input[i]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	want := "start **** middle **** end\n"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}

func TestWriter_LongestFirstAndShortIgnored(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out, []string{"https://hooks.example/abc/tokentoken", "tokentoken", "abc", ""})
	_, _ = w.Write([]byte("url=https://hooks.example/abc/tokentoken tok=tokentoken abc"))
	_ = w.Close()
	if out.String() != "url=**** tok=**** abc" {
		t.Errorf("got %q", out.String())
	}
}

func TestWriter_EmitsPromptlyWithoutNewline(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out, []string{"secret-value"})
	_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	if out.Len() < 100-len("secret-value") {
		t.Errorf("held back too much: %d bytes out", out.Len())
	}
}

func TestWriter_NoSecretsPassThrough(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out, nil)
	_, _ = w.Write([]byte("abc"))
	if out.String() != "abc" {
		t.Errorf("got %q", out.String())
	}
}

func TestWriter_Concurrent(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out, []string{"secret-value"})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, _ = w.Write([]byte("line secret-value\n"))
			}
		}()
	}
	wg.Wait()
	_ = w.Flush()
	if strings.Contains(out.String(), "secret-value") {
		t.Error("secret leaked under concurrent writes")
	}
}

func TestString(t *testing.T) {
	if got := String("error at https://x/y?k=supersecret", []string{"supersecret"}); got != "error at https://x/y?k=****" {
		t.Errorf("got %q", got)
	}
}
