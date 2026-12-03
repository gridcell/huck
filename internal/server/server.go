// Package server implements the commands that run on the VPS (`huck server ...`).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/gridcell/huck/internal/caddy"
	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/docker"
	"github.com/gridcell/huck/internal/state"
)

// DefaultDataDir is where huck keeps its state on the server.
const DefaultDataDir = "/var/lib/huck"

// HelperImage is used for volume copies and backups.
const HelperImage = "busybox:1"

// DataDir returns the data directory, honouring HUCK_DATA_DIR.
func DataDir() string {
	if d := os.Getenv("HUCK_DATA_DIR"); d != "" {
		return d
	}
	return DefaultDataDir
}

// Server holds the server-side dependencies.
type Server struct {
	Dir    string
	Store  *state.Store
	Docker *docker.Client
	Caddy  *caddy.Manager
	Out    io.Writer
}

// Open opens the state database. The data directory must exist (huck setup creates it).
func Open(out io.Writer) (*Server, error) {
	dir := DataDir()
	if _, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("%s does not exist: run `huck setup` first", dir)
	}
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, err
	}
	d := &docker.Client{Log: out}
	return &Server{
		Dir:    dir,
		Store:  st,
		Docker: d,
		Caddy:  &caddy.Manager{Dir: filepath.Join(dir, "caddy"), Docker: d},
		Out:    out,
	}, nil
}

func (s *Server) Close() error { return s.Store.Close() }

func (s *Server) logf(format string, a ...any) {
	fmt.Fprintf(s.Out, format+"\n", a...)
}

// Paths.

func (s *Server) envDir(app, env string) string { return filepath.Join(s.Dir, "apps", app, env) }
func (s *Server) releaseDir(app, env, release string) string {
	return filepath.Join(s.envDir(app, env), "releases", release)
}
func (s *Server) secretsPath(app, env string) string {
	return filepath.Join(s.envDir(app, env), "secrets.env")
}
func (s *Server) backupDir(app, env string) string { return filepath.Join(s.Dir, "backups", app, env) }

// Names.

func webName(app, env, release string) string { return app + "-" + env + "-" + release }
func workerName(app, env, release, w string) string {
	return app + "-" + env + "-" + release + "-" + w
}
func sidecarName(app, env string) string        { return "huck-ts-" + app + "-" + env }
func volumeName(app, env, volume string) string { return app + "-" + env + "-" + volume }

var releaseRe = regexp.MustCompile(`^[0-9]{14}$`)

// NewRelease returns a release id based on the current UTC time.
func NewRelease() string { return time.Now().UTC().Format("20060102150405") }

// Settings are server-wide options written by `huck setup`.
type Settings struct {
	HTTPPort  int `json:"http_port"`
	HTTPSPort int `json:"https_port"`
}

func (s *Server) settings() Settings {
	var st Settings
	b, err := os.ReadFile(filepath.Join(s.Dir, "settings.json"))
	if err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

// Lock is an exclusive per-app/env lock held for the duration of a deploy,
// rollback, restore or destroy. The OS releases it if the process dies.
type Lock struct{ f *os.File }

func (s *Server) lock(app, env, what string) (*Lock, error) {
	dir := filepath.Join(s.Dir, "locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, app+"-"+env+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder, _ := os.ReadFile(path)
		f.Close()
		return nil, fmt.Errorf("%s-%s is locked by another operation: %s", app, env, strings.TrimSpace(string(holder)))
	}
	f.Truncate(0)
	fmt.Fprintf(f, "%s started %s (pid %d)\n", what, time.Now().UTC().Format(time.RFC3339), os.Getpid())
	return &Lock{f: f}, nil
}

func (l *Lock) Unlock() {
	l.f.Truncate(0)
	syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}

// applyRoutes rebuilds the Caddy config from every deployed environment.
func (s *Server) applyRoutes(ctx context.Context) error {
	envs, err := s.Store.Envs("")
	if err != nil {
		return err
	}
	var routes []caddy.Route
	for _, e := range envs {
		sp := e.Spec
		if !sp.Routed() {
			continue
		}
		upstream := fmt.Sprintf("%s:%d", webName(e.App, e.Env, e.Release), sp.Port)
		var user string
		if sp.BasicAuth != nil {
			user = sp.BasicAuth.User
		}
		if sp.Host != "" {
			routes = append(routes, caddy.Route{Hosts: []string{sp.Host}, Upstream: upstream, BasicUser: user, BasicHash: e.BasicHash})
		}
		if sp.Tailnet != nil {
			routes = append(routes, caddy.Route{Hosts: []string{caddy.TailnetHost(sp.Tailnet.Hostname)}, Upstream: upstream,
				BasicUser: user, BasicHash: e.BasicHash, Tailnet: true})
		}
	}
	return s.Caddy.Apply(ctx, routes)
}

// Init prepares the data directory, network and Caddy. It is safe to run again.
func (s *Server) Init(ctx context.Context, st Settings) error {
	for _, d := range []string{"apps", "backups", "locks", "caddy", "bin"} {
		if err := os.MkdirAll(filepath.Join(s.Dir, d), 0o755); err != nil {
			return err
		}
	}
	if st.HTTPPort != 0 || st.HTTPSPort != 0 {
		b, _ := json.Marshal(st)
		if err := os.WriteFile(filepath.Join(s.Dir, "settings.json"), b, 0o644); err != nil {
			return err
		}
	}
	if err := s.ensureInfra(ctx); err != nil {
		return err
	}
	return s.applyRoutes(ctx)
}

func (s *Server) ensureInfra(ctx context.Context) error {
	if err := s.Docker.EnsureNetwork(ctx); err != nil {
		return err
	}
	st := s.settings()
	return s.Caddy.Ensure(ctx, caddy.Ports{HTTP: st.HTTPPort, HTTPS: st.HTTPSPort})
}

// currentContainers returns the containers of an app/env, split by role.
func (s *Server) containers(ctx context.Context, app, env string) (web, workers []docker.Container, err error) {
	all, err := s.Docker.List(ctx, docker.LabelApp+"="+app, docker.LabelEnv+"="+env)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range all {
		switch c.Labels[docker.LabelRole] {
		case "web":
			web = append(web, c)
		case "worker":
			workers = append(workers, c)
		}
	}
	return web, workers, nil
}

// readSecrets reads the secrets file of an app/env.
func (s *Server) readSecrets(app, env string) (map[string]string, error) {
	return config.ReadDotenv(s.secretsPath(app, env))
}

func (s *Server) writeSecrets(app, env string, m map[string]string) error {
	if err := os.MkdirAll(s.envDir(app, env), 0o755); err != nil {
		return err
	}
	return writeEnvFile(s.secretsPath(app, env), m)
}

// writeEnvFile writes a docker --env-file with mode 0600.
func writeEnvFile(path string, m map[string]string) error {
	var b strings.Builder
	for _, k := range sortedKeys(m) {
		v := m[k]
		if strings.ContainsAny(v, "\n\r") {
			return fmt.Errorf("value of %s contains a newline, which docker env files do not support", k)
		}
		fmt.Fprintf(&b, "%s=%s\n", k, v)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var errNotDeployed = errors.New("not deployed")

// Reported wraps an error that was already written to the output, so the CLI
// exits non-zero without printing it again.
type Reported struct{ Err error }

func (r Reported) Error() string { return r.Err.Error() }
func (r Reported) Unwrap() error { return r.Err }

func (s *Server) mustEnv(app, env string) (*state.Env, error) {
	e, err := s.Store.GetEnv(app, env)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, fmt.Errorf("%s-%s: %w", app, env, errNotDeployed)
	}
	return e, nil
}
