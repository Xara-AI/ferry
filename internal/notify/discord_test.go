package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
)

func fieldsOf(e discordEmbed) map[string]string {
	m := map[string]string{}
	for _, f := range e.Fields {
		m[f.Name] = f.Value
	}
	return m
}

func TestDiscordPayload(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	start := time.Date(2026, 12, 16, 8, 51, 0, 0, time.UTC)
	const repo = "git@github.com:o/r.git"

	// Started by a push: the end revision is not resolved yet, but the
	// requested one is a full commit id and must be shortened.
	d := &store.Deployment{ID: 34, ProjectName: "my_site", ServerName: "production", Trigger: "webhook",
		TriggeredBy: "github:octo_cat", Revision: b, StartRevision: a, StartedAt: start}
	e := discordPayload("deployment.started", d, repo).Embeds[0]
	f := fieldsOf(e)
	if e.Title != `🚀 Deploying my\_site to production` || e.Color != colorStarted || e.Footer.Text != "ferry · #34" ||
		e.Timestamp == nil || !e.Timestamp.Equal(start) {
		t.Errorf("started = %+v", e)
	}
	if want := "[`aaaaaaa` → `bbbbbbb`](https://github.com/o/r/compare/" + a + ".." + b + ")"; f["Revision"] != want {
		t.Errorf("revision = %q, want %q", f["Revision"], want)
	}
	if _, ok := f["Duration"]; ok || f["Triggered by"] != `octo\_cat (push)` {
		t.Errorf("started fields = %v", f)
	}

	d.EndRevision, d.FinishedAt = b, start.Add(25*time.Second)
	e = discordPayload("deployment.succeeded", d, "").Embeds[0]
	if f = fieldsOf(e); e.Color != colorSucceeded || f["Duration"] != "25s" || f["Revision"] != "`aaaaaaa` → `bbbbbbb`" {
		t.Errorf("succeeded = %+v", e)
	}

	d.FailedStep, d.Error = "build", "```"+strings.Repeat("é", 5000)
	e = discordPayload("deployment.failed", d, repo).Embeds[0]
	if fieldsOf(e)["Failed at"] != "build" || e.Color != colorFailed || strings.Count(e.Description, "```") != 2 ||
		len([]rune(e.Description)) > 4096 {
		t.Errorf("failed = %+v", e)
	}
	d.Cancelled = true
	e = discordPayload("deployment.failed", d, repo).Embeds[0]
	if !strings.Contains(e.Title, "Cancelled") || e.Color != colorNeutral || e.Description != "" {
		t.Errorf("cancelled = %+v", e)
	}
}

func TestRevisions(t *testing.T) {
	a := strings.Repeat("a", 40)
	const repo = "https://github.com/o/r"
	for _, tc := range []struct{ start, end, want string }{
		{"", a, "[`aaaaaaa`](" + repo + "/commit/" + a + ")"},
		{a, a, "[`aaaaaaa`](" + repo + "/commit/" + a + ")"},
		{a, "release/long-branch", "`aaaaaaa` → `release/long-branch`"},
		{"", "", ""},
	} {
		if got := revisions(&store.Deployment{StartRevision: tc.start, Revision: tc.end}, repo); got != tc.want {
			t.Errorf("%q..%q = %q, want %q", tc.start, tc.end, got, tc.want)
		}
	}
}

func TestGithubURL(t *testing.T) {
	for remote, want := range map[string]string{
		"git@github.com:o/r.git":                 "https://github.com/o/r",
		"ssh://git@github.com/o/r.git":           "https://github.com/o/r",
		"https://user:ghp_secret@github.com/o/r": "https://github.com/o/r",
		"git@gitlab.com:o/r.git":                 "",
		"https://github.com.evil.example/o/r":    "",
		"/srv/git/r.git":                         "",
		"":                                       "",
	} {
		if got := githubURL(remote); got != want {
			t.Errorf("githubURL(%q) = %q, want %q", remote, got, want)
		}
	}
}
