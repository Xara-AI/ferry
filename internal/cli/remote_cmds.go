package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/Xara-AI/ferry/internal/client"
)

func runDeploy(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	revision := fs.String("revision", "", "sha, branch or tag (default: the server's branch)")
	follow := fs.Bool("follow", false, "stream the log until the deployment finishes")
	usage(fs, stderr, "ferry deploy PROJECT SERVER [--revision REF] [--follow]")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("give a project and a server")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	id, err := c.Deploy(ctx, pos[0], pos[1], *revision)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stderr, "deployment %d queued\n", id)
	_, _ = fmt.Fprintln(stdout, id)
	if !*follow {
		return nil
	}
	return followAndReport(ctx, c, id, stdout)
}

func followAndReport(ctx context.Context, c *client.Client, id int64, stdout io.Writer) error {
	if err := c.Follow(ctx, id, stdout, time.Second); err != nil {
		return err
	}
	d, err := c.GetDeployment(ctx, id)
	if err != nil {
		return err
	}
	if d.Status != "succeeded" {
		return fmt.Errorf("deployment %d failed at %s: %s", id, d.FailedStep, d.Error)
	}
	return nil
}

func runList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	project := fs.String("project", "", "only this project")
	server := fs.String("server", "", "only this server (needs --project)")
	limit := fs.Int("limit", 20, "how many deployments")
	usage(fs, stderr, "ferry list [--project P] [--server S] [--limit N]")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	list, err := c.ListDeployments(context.Background(), *project, *server, *limit)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "%-6s %-16s %-16s %-10s %-8s %-14s %-12s %s\n",
		"ID", "PROJECT", "SERVER", "STATUS", "TRIGGER", "REVISION", "DURATION", "QUEUED")
	for _, d := range list {
		status := d.Status
		if d.Cancelled {
			status = "cancelled"
		}
		dur := "-"
		if d.DurationMS != nil {
			dur = (time.Duration(*d.DurationMS) * time.Millisecond).Round(100 * time.Millisecond).String()
		}
		rev := d.EndRevision
		if rev == "" {
			rev = d.Revision
		}
		if len(rev) > 12 {
			rev = rev[:12]
		}
		_, _ = fmt.Fprintf(stdout, "%-6d %-16s %-16s %-10s %-8s %-14s %-12s %s\n",
			d.ID, d.Project, d.Server, status, d.Trigger, rev, dur, d.QueuedAt.Local().Format("2006-01-02 15:04:05"))
	}
	return nil
}

func runLog(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	fs.SetOutput(stderr)
	follow := fs.Bool("follow", false, "keep streaming until the deployment finishes")
	usage(fs, stderr, "ferry log ID [--follow]")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("give one deployment id")
	}
	id, err := strconv.ParseInt(pos[0], 10, 64)
	if err != nil {
		return fmt.Errorf("deployment id must be a number")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *follow {
		return followAndReport(ctx, c, id, stdout)
	}
	var offset int64
	for {
		chunk, err := c.Log(ctx, id, offset)
		if err != nil {
			return err
		}
		if chunk.Data == "" {
			return nil
		}
		_, _ = io.WriteString(stdout, chunk.Data)
		offset = chunk.Next
	}
}
