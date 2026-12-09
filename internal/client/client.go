// Package client is a thin ferry API client, used by the CLI commands that
// talk to a running "ferry serve" (deploy, list, log).
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Client calls one ferry server with one token.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// New returns a client for baseURL (e.g. https://ferry.example.com).
func New(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// Error is an API error response.
type Error struct {
	Status  int
	Message string
	Fields  map[string]string
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	if len(e.Fields) > 0 {
		keys := make([]string, 0, len(e.Fields))
		for k := range e.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			msg += fmt.Sprintf("\n  %s: %s", k, e.Fields[k])
		}
	}
	return msg
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error  string            `json:"error"`
			Fields map[string]string `json:"fields"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &Error{Status: resp.StatusCode, Message: e.Error, Fields: e.Fields}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Step is one deployment step.
type Step struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Message    string `json:"message"`
	DurationMS *int64 `json:"duration_ms"`
}

// Deployment is a deployment as the API returns it.
type Deployment struct {
	ID            int64      `json:"id"`
	Project       string     `json:"project"`
	Server        string     `json:"server"`
	Status        string     `json:"status"`
	Cancelled     bool       `json:"cancelled"`
	Trigger       string     `json:"trigger"`
	TriggeredBy   string     `json:"triggered_by"`
	Revision      string     `json:"revision"`
	StartRevision string     `json:"start_revision"`
	EndRevision   string     `json:"end_revision"`
	FailedStep    string     `json:"failed_step"`
	Error         string     `json:"error"`
	QueuedAt      time.Time  `json:"queued_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	DurationMS    *int64     `json:"duration_ms"`
	Steps         []Step     `json:"steps"`
}

// Finished reports whether the deployment ended.
func (d *Deployment) Finished() bool { return d.Status == "succeeded" || d.Status == "failed" }

// Deploy queues a deployment and returns its ID.
func (c *Client) Deploy(ctx context.Context, project, server, revision string) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/projects/"+url.PathEscape(project)+"/servers/"+url.PathEscape(server)+"/deploy",
		map[string]string{"revision": revision}, &out)
	return out.ID, err
}

// ListDeployments lists recent deployments, newest first.
func (c *Client) ListDeployments(ctx context.Context, project, server string, limit int) ([]Deployment, error) {
	q := url.Values{}
	if project != "" {
		q.Set("project", project)
	}
	if server != "" {
		q.Set("server", server)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out struct {
		Deployments []Deployment `json:"deployments"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/deployments?"+q.Encode(), nil, &out)
	return out.Deployments, err
}

// GetDeployment returns one deployment with its steps.
func (c *Client) GetDeployment(ctx context.Context, id int64) (*Deployment, error) {
	var d Deployment
	err := c.do(ctx, http.MethodGet, "/v1/deployments/"+strconv.FormatInt(id, 10), nil, &d)
	return &d, err
}

// LogChunk is one read of a deployment log.
type LogChunk struct {
	Data     string `json:"data"`
	Next     int64  `json:"next"`
	Finished bool   `json:"finished"`
}

// Log reads the deployment log from byte offset after.
func (c *Client) Log(ctx context.Context, id, after int64) (*LogChunk, error) {
	var out LogChunk
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/v1/deployments/%d/log?after=%d", id, after), nil, &out)
	return &out, err
}

// Follow streams a deployment log to w until the deployment finishes and
// the log is drained. poll is the delay between empty reads.
func (c *Client) Follow(ctx context.Context, id int64, w io.Writer, poll time.Duration) error {
	var offset int64
	for {
		chunk, err := c.Log(ctx, id, offset)
		if err != nil {
			return err
		}
		if chunk.Data != "" {
			_, _ = io.WriteString(w, chunk.Data)
			offset = chunk.Next
			continue
		}
		if chunk.Finished {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}
