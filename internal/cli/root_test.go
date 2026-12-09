package cli

import (
	"bytes"
	"strings"
	"testing"
)

func run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = RunWithIO(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRun_NoArgsPrintsUsage(t *testing.T) {
	code, _, stderr := run(t)
	if code != 2 {
		t.Errorf("code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "Usage:") {
		t.Errorf("stderr = %q, want usage text", stderr)
	}
}

func TestRun_UnknownCommand(t *testing.T) {
	code, _, stderr := run(t, "bogus")
	if code != 2 {
		t.Errorf("code = %d, want 2", code)
	}
	if !strings.Contains(stderr, `unknown command "bogus"`) {
		t.Errorf("stderr = %q, want unknown command message", stderr)
	}
}

func TestRun_Help(t *testing.T) {
	code, stdout, _ := run(t, "--help")
	if code != 0 || !strings.Contains(stdout, "Usage:") {
		t.Errorf("code = %d stdout = %q", code, stdout)
	}
}

func TestRun_Version(t *testing.T) {
	code, stdout, _ := run(t, "version")
	if code != 0 {
		t.Errorf("code = %d, want 0", code)
	}
	if !strings.HasPrefix(stdout, "ferry ") {
		t.Errorf("stdout = %q, want it to start with ferry", stdout)
	}
}
