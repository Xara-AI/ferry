package server

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/store"
)

// Response and request types. Every field that leaves the API is listed
// here explicitly: no private key, and secrets only masked (the one
// exception is a freshly generated webhook secret, shown once).

type commandDTO struct {
	Name    string `json:"name"`
	Run     string `json:"run"`
	Timeout int    `json:"timeout"` // seconds, 0 = default (600)
}

func toCommands(in []store.Command) []commandDTO {
	out := make([]commandDTO, 0, len(in))
	for _, c := range in {
		out = append(out, commandDTO{Name: c.Name, Run: c.Run, Timeout: int(c.Timeout / time.Second)})
	}
	return out
}

func fromCommands(field string, in []commandDTO, fe fieldErrors) []store.Command {
	out := make([]store.Command, 0, len(in))
	for i, c := range in {
		switch {
		case strings.TrimSpace(c.Name) == "":
			fe.add(field, "command "+strconv.Itoa(i)+": name is required")
		case strings.TrimSpace(c.Run) == "":
			fe.add(field, "command "+strconv.Itoa(i)+": run is required")
		case c.Timeout < 0:
			fe.add(field, "command "+strconv.Itoa(i)+": timeout must be >= 0 seconds")
		}
		out = append(out, store.Command{Name: c.Name, Run: c.Run, Timeout: time.Duration(c.Timeout) * time.Second})
	}
	return out
}

type projectDTO struct {
	ID               int64        `json:"id"`
	Name             string       `json:"name"`
	RepoURL          string       `json:"repo_url"`
	DeployPublicKey  string       `json:"deploy_public_key"`
	DeployKeyFP      string       `json:"deploy_key_fingerprint"`
	WebhookURL       string       `json:"webhook_url"`
	WebhookSecret    string       `json:"webhook_secret"` // masked, except once on create/rotate
	BuildCommands    []commandDTO `json:"build_commands"`
	BuildOutputPaths []string     `json:"build_output_paths"`
	BuildImage       string       `json:"build_image"`
	Paused           bool         `json:"paused"`
	PausedReason     string       `json:"paused_reason"`
	CreatedAt        time.Time    `json:"created_at"`
	UpdatedAt        time.Time    `json:"updated_at"`
}

func (s *Server) toProject(p *store.Project) projectDTO {
	return projectDTO{
		ID: p.ID, Name: p.Name, RepoURL: maskRepoURL(p.RepoURL),
		DeployPublicKey: p.DeployKeyPublic, DeployKeyFP: keys.Fingerprint(p.DeployKeyPublic),
		WebhookURL:    s.webhookURL(p.Name),
		WebhookSecret: maskSecret(p.WebhookSecret),
		BuildCommands: toCommands(p.BuildCommands), BuildOutputPaths: p.BuildOutputPaths, BuildImage: p.BuildImage,
		Paused: p.Paused, PausedReason: p.PausedReason,
		CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

func (s *Server) webhookURL(project string) string {
	path := "/v1/hooks/github/" + url.PathEscape(project)
	if s.cfg.PublicURL == "" {
		return path // public_url not configured: relative
	}
	return s.cfg.PublicURL + path
}

type hostKeyDTO struct {
	State           string     `json:"state"` // unknown | pending | confirmed | changed
	Key             string     `json:"key,omitempty"`
	Fingerprint     string     `json:"fingerprint,omitempty"`
	SeenKey         string     `json:"seen_key,omitempty"`
	SeenFingerprint string     `json:"seen_fingerprint,omitempty"`
	SeenAt          *time.Time `json:"seen_at,omitempty"`
}

type lockDTO struct {
	Busy              bool    `json:"busy"`
	RunningDeployment int64   `json:"running_deployment,omitempty"`
	QueuedDeployments []int64 `json:"queued_deployments"`
}

// archiveProbe is the cached "can this server extract archives" answer.
// State: unknown (never probed, or probed for another user/host/port),
// ok, or failed (with error).
type archiveProbe struct {
	State     string     `json:"state"`
	Error     string     `json:"error"`
	CheckedAt *time.Time `json:"checked_at"`
}

func toArchiveProbe(v *store.Server) archiveProbe {
	pr := v.ArchiveProbe
	if pr.Target != fmt.Sprintf("%s@%s:%d", v.User, v.Host, v.Port) || pr.CheckedAt.IsZero() {
		return archiveProbe{State: "unknown"}
	}
	if pr.OK {
		return archiveProbe{State: "ok", CheckedAt: timePtr(pr.CheckedAt)}
	}
	return archiveProbe{State: "failed", Error: pr.Detail, CheckedAt: timePtr(pr.CheckedAt)}
}

type serverDTO struct {
	ID               int64        `json:"id"`
	Project          string       `json:"project"`
	Name             string       `json:"name"`
	Host             string       `json:"host"`
	Port             int          `json:"port"`
	User             string       `json:"user"`
	RemotePath       string       `json:"remote_path"`
	Branch           string       `json:"branch"`
	AutoDeploy       bool         `json:"auto_deploy"`
	Subdirectory     string       `json:"subdirectory"`
	ExcludePatterns  []string     `json:"exclude_patterns"`
	BeforeCommands   []commandDTO `json:"before_commands"`
	AfterCommands    []commandDTO `json:"after_commands"`
	CurrentRevision  string       `json:"current_revision"`
	TransferStrategy string       `json:"transfer_strategy"`
	TransferMode     string       `json:"transfer_mode"`
	ArchiveProbe     archiveProbe `json:"archive_probe"`
	Locale           string       `json:"locale"`
	SSHPublicKey     string       `json:"ssh_public_key"`
	SSHKeyFP         string       `json:"ssh_key_fingerprint"`
	HostKey          hostKeyDTO   `json:"host_key"`
	Lock             lockDTO      `json:"lock"`
	CreatedAt        time.Time    `json:"created_at"`
	UpdatedAt        time.Time    `json:"updated_at"`
}

func (s *Server) toServer(project string, v *store.Server) serverDTO {
	hk := hostKeyDTO{State: remote.HostKeyState(v.HostKey, v.HostKeySeen)}
	if v.HostKey != "" {
		hk.Key, hk.Fingerprint = v.HostKey, keys.Fingerprint(v.HostKey)
	}
	if v.HostKeySeen != "" {
		hk.SeenKey, hk.SeenFingerprint, hk.SeenAt = v.HostKeySeen, keys.Fingerprint(v.HostKeySeen), timePtr(v.HostKeySeenAt)
	}
	running, queued := s.mgr.ServerState(v.ID)
	if queued == nil {
		queued = []int64{}
	}
	return serverDTO{
		ID: v.ID, Project: project, Name: v.Name, Host: v.Host, Port: v.Port, User: v.User,
		RemotePath: v.RemotePath, Branch: v.Branch, AutoDeploy: v.AutoDeploy, Subdirectory: v.Subdirectory,
		ExcludePatterns: v.ExcludePatterns, BeforeCommands: toCommands(v.BeforeCommands),
		AfterCommands: toCommands(v.AfterCommands), CurrentRevision: v.CurrentRevision,
		TransferStrategy: v.TransferStrategy, TransferMode: mode(v.TransferMode), ArchiveProbe: toArchiveProbe(v),
		Locale:       v.Locale,
		SSHPublicKey: v.SSHKeyPublic, SSHKeyFP: keys.Fingerprint(v.SSHKeyPublic), HostKey: hk,
		Lock:      lockDTO{Busy: running != 0, RunningDeployment: running, QueuedDeployments: queued},
		CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt,
	}
}

type notificationDTO struct {
	ID        int64     `json:"id"`
	Project   string    `json:"project,omitempty"` // empty = global
	Name      string    `json:"name"`
	URL       string    `json:"url"`    // masked
	Secret    string    `json:"secret"` // "****" when set, "" when not
	Format    string    `json:"format"`
	Events    []string  `json:"events"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func toNotification(n *store.Notification, project string) notificationDTO {
	return notificationDTO{ID: n.ID, Project: project, Name: n.Name, URL: MaskURL(n.URL), Secret: maskSecret(n.Secret), Format: n.Format,
		Events: n.Events, Enabled: n.Enabled, CreatedAt: n.CreatedAt, UpdatedAt: n.UpdatedAt}
}

type deliveryDTO struct {
	ID             int64      `json:"id"`
	DeliveryID     string     `json:"delivery_id"` // the X-Ferry-Delivery header
	NotificationID int64      `json:"notification_id"`
	DeploymentID   int64      `json:"deployment_id"`
	Event          string     `json:"event"`
	Status         string     `json:"status"` // pending | delivered | failed
	Attempts       int        `json:"attempts"`
	LastStatus     int        `json:"last_status"` // last HTTP status, 0 = no response
	LastError      string     `json:"last_error"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"` // set while pending
	DeliveredAt    *time.Time `json:"delivered_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

func toDelivery(d *store.Delivery) deliveryDTO {
	out := deliveryDTO{ID: d.ID, DeliveryID: d.UID, NotificationID: d.NotificationID, DeploymentID: d.DeploymentID,
		Event: d.Event, Status: d.Status, Attempts: d.Attempts, LastStatus: d.LastStatus, LastError: d.LastError,
		DeliveredAt: timePtr(d.DeliveredAt), CreatedAt: d.CreatedAt}
	if d.Status == store.DeliveryPending {
		out.NextAttemptAt = timePtr(d.NextAttemptAt)
	}
	return out
}

type stepDTO struct {
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	Message    string     `json:"message"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	DurationMS *int64     `json:"duration_ms"`
}

type deploymentDTO struct {
	ID            int64      `json:"id"`
	Project       string     `json:"project"`
	Server        string     `json:"server"`
	Status        string     `json:"status"`
	Cancelled     bool       `json:"cancelled"`
	FullBuild     bool       `json:"full_build_upload"`
	Trigger       string     `json:"trigger"`
	TriggeredBy   string     `json:"triggered_by"`
	Token         string     `json:"token"` // API token that asked for it, "" for webhooks
	Revision      string     `json:"revision"`
	StartRevision string     `json:"start_revision"`
	EndRevision   string     `json:"end_revision"`
	FailedStep    string     `json:"failed_step"`
	Error         string     `json:"error"`
	QueuedAt      time.Time  `json:"queued_at"`
	StartedAt     *time.Time `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	DurationMS    *int64     `json:"duration_ms"`
	Steps         []stepDTO  `json:"steps,omitempty"`
}

func toDeployment(d *store.Deployment, withSteps bool) deploymentDTO {
	out := deploymentDTO{
		ID: d.ID, Project: d.ProjectName, Server: d.ServerName, Status: d.Status, Cancelled: d.Cancelled,
		FullBuild: d.FullBuildUpload, Trigger: d.Trigger, TriggeredBy: d.TriggeredBy, Token: d.Token, Revision: d.Revision, StartRevision: d.StartRevision,
		EndRevision: d.EndRevision, FailedStep: d.FailedStep, Error: d.Error, QueuedAt: d.QueuedAt,
		StartedAt: timePtr(d.StartedAt), FinishedAt: timePtr(d.FinishedAt), DurationMS: durMS(d.StartedAt, d.FinishedAt),
	}
	if withSteps {
		out.Steps = []stepDTO{}
		for _, s := range d.Steps {
			out.Steps = append(out.Steps, stepDTO{Name: s.Name, Status: s.Status, Message: s.Message,
				StartedAt: timePtr(s.StartedAt), FinishedAt: timePtr(s.FinishedAt), DurationMS: durMS(s.StartedAt, s.FinishedAt)})
		}
	}
	return out
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func durMS(a, b time.Time) *int64 {
	if a.IsZero() || b.IsZero() {
		return nil
	}
	ms := b.Sub(a).Milliseconds()
	return &ms
}

// maskSecret hides a whole secret.
func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	return "****"
}

// MaskURL keeps a URL's scheme, host and leading path, hiding the last two
// path segments (where webhook IDs and tokens live) and any query:
// https://discord.com/api/webhooks/…/****.
func MaskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "****"
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	keep := ""
	if len(segs) >= 3 {
		keep = "/" + strings.Join(segs[:len(segs)-2], "/")
	}
	return u.Scheme + "://" + u.Host + keep + "/…/****"
}

// maskRepoURL hides a password embedded in a repo URL.
func maskRepoURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.Scheme == "" {
		return raw
	}
	if _, ok := u.User.Password(); ok {
		u.User = url.UserPassword(u.User.Username(), "****")
	}
	return u.String()
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func validName(fe fieldErrors, field, v string) {
	if !nameRe.MatchString(v) {
		fe.add(field, "must be 1-63 characters of a-z, 0-9, '.', '_' or '-', starting with a letter or digit")
	}
}

var revisionRe = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

func validExcludes(fe fieldErrors, patterns []string) {
	if _, err := gitrepo.NewExcluder(patterns); err != nil {
		fe.add("exclude_patterns", err.Error())
	}
}

func mode(m string) string {
	if m == "" {
		return store.TransferModeAuto
	}
	return m
}
