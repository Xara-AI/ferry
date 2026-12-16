package notify

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
)

// Embed accent colors.
const (
	colorStarted   = 0x3498DB // blue
	colorSucceeded = 0x2ECC71 // green
	colorFailed    = 0xE74C3C // red
	colorNeutral   = 0x95A5A6 // grey: cancelled, test
)

type discordMessage struct {
	Embeds []discordEmbed `json:"embeds"`
	// Branch names and errors end up in the text: never ping.
	AllowedMentions discordMentions `json:"allowed_mentions"`
}

type discordMentions struct {
	Parse []string `json:"parse"`
}

type discordEmbed struct {
	Title       string         `json:"title"`
	Description string         `json:"description,omitempty"`
	Color       int            `json:"color"`
	Fields      []discordField `json:"fields,omitempty"`
	Footer      discordFooter  `json:"footer"`
	Timestamp   *time.Time     `json:"timestamp,omitempty"`
}

type discordField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

type discordFooter struct {
	Text string `json:"text"`
}

// discordPayload renders event as one embed. Revisions link to GitHub when
// repoURL is a github.com repository.
func discordPayload(event string, d *store.Deployment, repoURL string) discordMessage {
	where := escapeMarkdown(d.ProjectName) + " to " + escapeMarkdown(d.ServerName)
	e := discordEmbed{Footer: discordFooter{Text: "ferry · #" + strconv.FormatInt(d.ID, 10)}}
	field := func(name, value string) {
		if value != "" {
			e.Fields = append(e.Fields, discordField{Name: name, Value: value, Inline: true})
		}
	}
	field("Revision", revisions(d, githubURL(repoURL)))
	if !d.FinishedAt.IsZero() {
		field("Duration", duration(d))
	}
	field("Triggered by", triggeredBy(d))

	switch event {
	case "deployment.started":
		e.Title, e.Color = "🚀 Deploying "+where, colorStarted
	case "deployment.succeeded":
		e.Title, e.Color = "✅ Deployed "+where, colorSucceeded
	case "deployment.failed":
		field("Failed at", escapeMarkdown(d.FailedStep))
		if d.Cancelled {
			e.Title, e.Color = "🚫 Cancelled deploy of "+where, colorNeutral
			break
		}
		e.Title, e.Color = "❌ Failed to deploy "+where, colorFailed
		if d.Error != "" {
			e.Description = "```\n" + strings.ReplaceAll(truncate(d.Error, 1000), "```", "'''") + "\n```"
		}
	case EventTest:
		e.Title, e.Color = "🔔 ferry test notification", colorNeutral
		e.Description = "This webhook works. Sample deployment: " + where + "."
		e.Footer.Text = "ferry"
	default:
		e.Title, e.Color = event+": "+where, colorNeutral
	}

	if e.Timestamp = tp(d.FinishedAt); e.Timestamp == nil {
		e.Timestamp = tp(d.StartedAt)
	}
	return discordMessage{Embeds: []discordEmbed{e}, AllowedMentions: discordMentions{Parse: []string{}}}
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// revisions describes what is deployed: "old → new", or only the new one on
// a first deploy or a redeploy. repo is a GitHub page URL, or "".
func revisions(d *store.Deployment, repo string) string {
	start, end := d.StartRevision, d.EndRevision
	if end == "" { // not resolved yet: what was asked for
		end = d.Revision
	}
	if end == "" {
		return ""
	}
	if start == "" || start == end {
		if repo != "" && fullSHA.MatchString(end) {
			return "[" + code(end) + "](" + repo + "/commit/" + end + ")"
		}
		return code(end)
	}
	text := code(start) + " → " + code(end)
	if repo != "" && fullSHA.MatchString(start) && fullSHA.MatchString(end) {
		// Two dots: the direct diff ferry ships, which also works for rollbacks.
		return "[" + text + "](" + repo + "/compare/" + start + ".." + end + ")"
	}
	return text
}

// code formats a revision as inline code, commit ids shortened.
func code(rev string) string {
	if fullSHA.MatchString(rev) {
		rev = short(rev)
	}
	return "`" + strings.ReplaceAll(truncate(rev, 200), "`", "'") + "`"
}

func triggeredBy(d *store.Deployment) string {
	if d.Trigger == "webhook" {
		if pusher := strings.TrimPrefix(d.TriggeredBy, "github:"); pusher != "" {
			return escapeMarkdown(truncate(pusher, 200)) + " (push)"
		}
		return "push"
	}
	if d.TriggeredBy == "" {
		return escapeMarkdown(d.Trigger)
	}
	return escapeMarkdown(truncate(d.TriggeredBy, 200))
}

var githubPath = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// githubURL returns the web page of a github.com repository, or "" for any
// other remote. It is rebuilt from owner and name only, so credentials in
// the remote URL never end up in a message.
func githubURL(remote string) string {
	path, ok := strings.CutPrefix(remote, "git@github.com:")
	if !ok {
		u, err := url.Parse(remote)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
			return ""
		}
		path = u.Path
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if !githubPath.MatchString(path) {
		return ""
	}
	return "https://github.com/" + path
}

var markdown = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`,
	"[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`)

func escapeMarkdown(s string) string { return markdown.Replace(s) }

// truncate cuts s to at most n characters, never inside one.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
