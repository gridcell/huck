// Package docker is a thin wrapper around the docker CLI.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// Label keys put on every container huck creates.
const (
	LabelManaged = "huck.managed"
	LabelApp     = "huck.app"
	LabelEnv     = "huck.env"
	LabelRelease = "huck.release"
	LabelRole    = "huck.role" // web, worker, sidecar, caddy
	LabelWorker  = "huck.worker"
)

// Network is the shared bridge network for Caddy and all apps.
const Network = "huck"

// Client runs docker commands. Log receives the output of streaming commands.
type Client struct {
	Log io.Writer
	// ConfigDir, if set, is passed as --config (used for per-app registry logins).
	ConfigDir string
}

func (c *Client) cmd(ctx context.Context, args ...string) *exec.Cmd {
	if c.ConfigDir != "" {
		args = append([]string{"--config", c.ConfigDir}, args...)
	}
	return exec.CommandContext(ctx, "docker", args...)
}

// Output runs docker and returns trimmed stdout. Errors include stderr.
func (c *Client) Output(ctx context.Context, args ...string) (string, error) {
	cmd := c.cmd(ctx, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("docker %s: %s", args[0], msg)
	}
	return strings.TrimSpace(out.String()), nil
}

// Run runs docker and streams combined output to c.Log.
func (c *Client) Run(ctx context.Context, args ...string) error {
	return c.RunIn(ctx, nil, args...)
}

// RunIn is Run with stdin.
func (c *Client) RunIn(ctx context.Context, stdin io.Reader, args ...string) error {
	cmd := c.cmd(ctx, args...)
	w := c.Log
	if w == nil {
		w = io.Discard
	}
	var tail tailBuffer
	cmd.Stdout = io.MultiWriter(w, &tail)
	cmd.Stderr = io.MultiWriter(w, &tail)
	cmd.Stdin = stdin
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s failed: %w: %s", args[0], err, strings.TrimSpace(tail.String()))
	}
	return nil
}

// tailBuffer keeps the last 2 KB written, for error messages.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2048 {
		t.b = t.b[len(t.b)-2048:]
	}
	return len(p), nil
}
func (t *tailBuffer) String() string { return string(t.b) }

// Container is the subset of docker ps output huck uses.
type Container struct {
	ID      string
	Name    string
	Image   string
	State   string // running, exited, restarting, created, paused
	Status  string // human-readable, e.g. "Up 3 hours"
	Labels  map[string]string
	Created string
}

// List returns containers matching all the given label filters (key=value).
func (c *Client) List(ctx context.Context, labels ...string) ([]Container, error) {
	args := []string{"ps", "-a", "--no-trunc", "--format", "{{json .}}", "--filter", "label=" + LabelManaged + "=true"}
	for _, l := range labels {
		args = append(args, "--filter", "label="+l)
	}
	out, err := c.Output(ctx, args...)
	if err != nil {
		return nil, err
	}
	var res []Container
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		var raw struct {
			ID, Names, Image, State, Status, Labels, CreatedAt string
		}
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			return nil, err
		}
		res = append(res, Container{
			ID: raw.ID, Name: raw.Names, Image: raw.Image, State: raw.State,
			Status: raw.Status, Labels: parseLabels(raw.Labels), Created: raw.CreatedAt,
		})
	}
	return res, nil
}

func parseLabels(s string) map[string]string {
	m := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// Inspect holds the fields of docker inspect huck reads.
type Inspect struct {
	State struct {
		Status     string
		Running    bool
		Restarting bool
		ExitCode   int
		StartedAt  string
		Health     *struct{ Status string }
	}
	RestartCount    int
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress string }
	}
	Config struct {
		Labels map[string]string
		Image  string
	}
}

// InspectContainer returns details of one container.
func (c *Client) InspectContainer(ctx context.Context, name string) (*Inspect, error) {
	out, err := c.Output(ctx, "inspect", "--type", "container", name)
	if err != nil {
		return nil, err
	}
	var res []Inspect
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res) == 0 {
		return nil, fmt.Errorf("inspect %s: unexpected output", name)
	}
	return &res[0], nil
}

// Exists reports whether a container with this exact name exists.
func (c *Client) Exists(ctx context.Context, name string) bool {
	_, err := c.Output(ctx, "inspect", "--type", "container", "--format", "{{.Id}}", name)
	return err == nil
}

// ImageID returns the ID of a local image, or "" if absent.
func (c *Client) ImageID(ctx context.Context, ref string) string {
	id, err := c.Output(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
	if err != nil {
		return ""
	}
	return id
}

// EnsureNetwork creates the shared network if needed.
func (c *Client) EnsureNetwork(ctx context.Context) error {
	if _, err := c.Output(ctx, "network", "inspect", Network); err == nil {
		return nil
	}
	_, err := c.Output(ctx, "network", "create", "--label", LabelManaged+"=true", Network)
	return err
}

// EnsureVolume creates a named volume if needed.
func (c *Client) EnsureVolume(ctx context.Context, name string, labels ...string) error {
	if _, err := c.Output(ctx, "volume", "inspect", name); err == nil {
		return nil
	}
	args := []string{"volume", "create", "--label", LabelManaged + "=true"}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	_, err := c.Output(ctx, append(args, name)...)
	return err
}

// Remove force-removes containers, ignoring ones that do not exist.
func (c *Client) Remove(ctx context.Context, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := c.Output(ctx, append([]string{"rm", "-f"}, names...)...)
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return nil
	}
	return err
}

// Stop stops containers with a grace period in seconds.
func (c *Client) Stop(ctx context.Context, timeout int, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := c.Output(ctx, append([]string{"stop", "-t", fmt.Sprint(timeout)}, names...)...)
	return err
}

// Logs returns the last n lines of a container's logs.
func (c *Client) Logs(ctx context.Context, name string, n int) string {
	cmd := c.cmd(ctx, "logs", "--tail", fmt.Sprint(n), name)
	out, _ := cmd.CombinedOutput()
	return strings.TrimSpace(string(out))
}
