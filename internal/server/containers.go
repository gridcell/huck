package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gridcell/huck/internal/caddy"
	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/docker"
)

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// containerOpts describes one container to start from an app spec.
type containerOpts struct {
	spec      *config.Spec
	release   string
	name      string
	role      string // web, worker, hook, run
	worker    string
	envFile   string
	image     string
	command   []string
	resources config.Resources
	detach    bool
	remove    bool // --rm
	tty       bool // -it
}

// runArgs builds the docker run arguments for an app container.
func runArgs(o containerOpts) []string {
	sp := o.spec
	args := []string{"run"}
	if o.detach {
		args = append(args, "-d")
	}
	if o.remove {
		args = append(args, "--rm")
	}
	if o.tty {
		args = append(args, "-it")
	}
	args = append(args,
		"--name", o.name,
		"--network", docker.Network,
		"--label", docker.LabelManaged+"=true",
		"--label", docker.LabelApp+"="+sp.App,
		"--label", docker.LabelEnv+"="+sp.Env,
		"--label", docker.LabelRelease+"="+o.release,
		"--label", docker.LabelRole+"="+o.role,
		"--env-file", o.envFile,
	)
	if o.role == "web" {
		// A stable alias lets other apps on the network call this one.
		args = append(args, "--network-alias", sp.App+"-"+sp.Env)
	}
	if o.worker != "" {
		args = append(args, "--label", docker.LabelWorker+"="+o.worker)
	}
	if o.detach {
		args = append(args, "--restart", sp.Restart.Policy())
	}
	if o.resources.Memory != "" {
		args = append(args, "--memory", o.resources.Memory)
	}
	if o.resources.CPUs != "" {
		args = append(args, "--cpus", o.resources.CPUs)
	}
	for _, name := range sortedKeys(sp.Volumes) {
		args = append(args, "-v", volumeName(sp.App, sp.Env, name)+":"+sp.Volumes[name])
	}
	args = append(args, o.image)
	return append(args, o.command...)
}

// writeAppEnv writes the env file for a release: plain env vars plus the app's secrets.
func (s *Server) writeAppEnv(sp *config.Spec, release string, secrets map[string]string) (string, error) {
	m := map[string]string{}
	for k, v := range sp.EnvVars {
		m[k] = v
	}
	for _, name := range sp.AppSecrets() {
		m[name] = secrets[name]
	}
	m["HUCK_APP"] = sp.App
	m["HUCK_ENV"] = sp.Env
	m["HUCK_RELEASE"] = release
	dir := s.releaseDir(sp.App, sp.Env, release)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "app.env")
	return path, writeEnvFile(path, m)
}

var statusRe = regexp.MustCompile(`HTTP/[0-9.]+ ([0-9]{3})`)

// waitHealthy polls the container until it passes its health check.
//
// HTTP checks run from inside the Caddy container, so they use the same
// network path as real traffic and work with rootless Docker.
// A custom health path must return 2xx or 3xx. The default path "/" passes on
// any status below 500, so apps without a route at "/" still deploy.
func (s *Server) waitHealthy(ctx context.Context, sp *config.Spec, name string) error {
	hc := sp.Healthcheck
	deadline := time.Now().Add(hc.Timeout.D())
	url := fmt.Sprintf("http://%s:%d%s", name, sp.Port, hc.Path)
	strict := hc.Path != "/"
	var last string
	for {
		info, err := s.Docker.InspectContainer(ctx, name)
		if err != nil {
			return err
		}
		if !info.State.Running || info.State.Restarting || info.RestartCount > 0 {
			return fmt.Errorf("container stopped (exit code %d, restarts %d). Last log lines:\n%s",
				info.State.ExitCode, info.RestartCount, s.Docker.Logs(ctx, name, 30))
		}
		if !sp.Routed() {
			// No HTTP check: the container must stay up for 5 seconds.
			if started, err := time.Parse(time.RFC3339Nano, info.State.StartedAt); err == nil && time.Since(started) >= 5*time.Second {
				return nil
			}
		} else {
			out, _ := s.Docker.Output(ctx, "exec", caddy.Container, "sh", "-c",
				fmt.Sprintf("wget -S -O /dev/null -T 2 %q 2>&1 || true", url))
			if m := statusRe.FindAllStringSubmatch(out, -1); len(m) > 0 {
				code, _ := strconv.Atoi(m[len(m)-1][1])
				if (strict && code < 400) || (!strict && code < 500) {
					s.logf("  health check passed: GET %s -> %d", hc.Path, code)
					return nil
				}
				last = fmt.Sprintf("GET %s -> %d", hc.Path, code)
			} else {
				last = firstLine(out)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("health check timed out after %s (last result: %s). Last log lines:\n%s",
				hc.Timeout.D(), last, s.Docker.Logs(ctx, name, 30))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(hc.Interval.D()):
		}
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ensureSidecar starts (or replaces) the Tailscale container that joins the
// app to the tailnet. It serves HTTPS on the node's MagicDNS name and proxies
// to Caddy's internal listener, so traffic switching during deploys still
// happens in Caddy.
func (s *Server) ensureSidecar(ctx context.Context, sp *config.Spec, secrets map[string]string) error {
	name := sidecarName(sp.App, sp.Env)
	if sp.Tailnet == nil {
		return s.Docker.Remove(ctx, name)
	}
	if info, err := s.Docker.InspectContainer(ctx, name); err == nil {
		if info.Config.Labels["huck.ts-hostname"] == sp.Tailnet.Hostname {
			if !info.State.Running {
				_, err := s.Docker.Output(ctx, "start", name)
				return err
			}
			return nil
		}
		s.logf("  tailnet hostname changed; replacing %s", name)
		if err := s.Docker.Remove(ctx, name); err != nil {
			return err
		}
	}
	dir := filepath.Join(s.envDir(sp.App, sp.Env), "tailscale")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	serve := fmt.Sprintf(`{"TCP":{"443":{"HTTPS":true}},"Web":{"${TS_CERT_DOMAIN}:443":{"Handlers":{"/":{"Proxy":"http://%s:%d"}}}}}`,
		caddy.Container, caddy.TailnetPort)
	if err := os.WriteFile(filepath.Join(dir, "serve.json"), []byte(serve), 0o644); err != nil {
		return err
	}
	envFile := filepath.Join(s.envDir(sp.App, sp.Env), "tailscale.env") // outside the mounted dir
	if err := writeEnvFile(envFile, map[string]string{
		"TS_AUTHKEY":             secrets[sp.Tailnet.AuthKeySecret],
		"TS_HOSTNAME":            sp.Tailnet.Hostname,
		"TS_STATE_DIR":           "/var/lib/tailscale",
		"TS_USERSPACE":           "true",
		"TS_SERVE_CONFIG":        "/config/serve.json",
		"TS_AUTH_ONCE":           "true",
		"TS_ACCEPT_DNS":          "false",
		"TS_ENABLE_HEALTH_CHECK": "false",
	}); err != nil {
		return err
	}
	s.logf("  starting tailnet sidecar %s (hostname %s)", name, sp.Tailnet.Hostname)
	_, err := s.Docker.Output(ctx, "run", "-d",
		"--name", name,
		"--network", docker.Network,
		"--restart", "unless-stopped",
		"--label", docker.LabelManaged+"=true",
		"--label", docker.LabelApp+"="+sp.App,
		"--label", docker.LabelEnv+"="+sp.Env,
		"--label", docker.LabelRole+"=sidecar",
		"--label", "huck.ts-hostname="+sp.Tailnet.Hostname,
		"--env-file", envFile,
		"-v", "huck-ts-"+sp.App+"-"+sp.Env+":/var/lib/tailscale",
		"-v", dir+":/config:ro",
		"tailscale/tailscale:stable")
	return err
}
