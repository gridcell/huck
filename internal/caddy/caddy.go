// Package caddy builds Caddy's JSON config from huck's routes and applies it.
//
// Caddy runs in the container "huck-caddy". Its admin API listens on localhost
// inside that container only, so app containers on the shared network cannot
// reach it. huck writes the config to a host directory mounted at /etc/huck and
// runs `caddy reload` with docker exec.
package caddy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/gridcell/huck/internal/docker"
)

const (
	Container = "huck-caddy"
	Image     = "caddy:2"
	// TailnetPort is the internal plain-HTTP listener that Tailscale sidecars
	// proxy to. It is not published on the host.
	TailnetPort = 8080
	configName  = "caddy.json"
)

// Route sends requests for Hosts to Upstream (container:port).
type Route struct {
	Hosts     []string
	Upstream  string
	BasicUser string
	BasicHash string // bcrypt
	// Tailnet routes are served on the internal listener only.
	Tailnet bool
}

// TailnetHost returns the host pattern that matches a Tailscale node's MagicDNS name.
func TailnetHost(hostname string) string { return hostname + ".*.ts.net" }

// Build returns the full Caddy JSON config for the given routes.
func Build(routes []Route) ([]byte, error) {
	sort.Slice(routes, func(i, j int) bool { return routes[i].Hosts[0] < routes[j].Hosts[0] })
	var public, tailnet []any
	for _, r := range routes {
		var handle []any
		if r.BasicUser != "" {
			handle = append(handle, map[string]any{
				"handler": "authentication",
				"providers": map[string]any{"http_basic": map[string]any{
					"hash":     map[string]any{"algorithm": "bcrypt"},
					"accounts": []any{map[string]any{"username": r.BasicUser, "password": r.BasicHash}},
				}},
			})
		}
		handle = append(handle, map[string]any{
			"handler":   "reverse_proxy",
			"upstreams": []any{map[string]any{"dial": r.Upstream}},
		})
		route := map[string]any{
			"match":    []any{map[string]any{"host": r.Hosts}},
			"handle":   handle,
			"terminal": true,
		}
		if r.Tailnet {
			tailnet = append(tailnet, route)
		} else {
			public = append(public, route)
		}
	}
	if public == nil {
		public = []any{}
	}
	if tailnet == nil {
		tailnet = []any{}
	}
	cfg := map[string]any{
		"admin": map[string]any{"listen": "localhost:2019"},
		"apps": map[string]any{"http": map[string]any{"servers": map[string]any{
			// Listening on :443 only lets Caddy add its own :80 server for
			// HTTP->HTTPS redirects and ACME challenges.
			"public": map[string]any{
				"listen": []string{":443"},
				"routes": public,
			},
			"tailnet": map[string]any{
				"listen":          []string{fmt.Sprintf(":%d", TailnetPort)},
				"routes":          tailnet,
				"automatic_https": map[string]any{"disable": true},
			},
		}}},
	}
	return json.MarshalIndent(cfg, "", "  ")
}

// Manager applies config to the running Caddy container.
type Manager struct {
	Dir    string // host directory mounted at /etc/huck
	Docker *docker.Client
}

// Apply writes the config and reloads Caddy. Caddy validates the config first
// and keeps the old one if the new one is invalid.
func (m *Manager) Apply(ctx context.Context, routes []Route) error {
	b, err := Build(routes)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(m.Dir, configName), b); err != nil {
		return err
	}
	if _, err := m.Docker.Output(ctx, "exec", Container, "caddy", "reload", "--config", "/etc/huck/"+configName, "--force"); err != nil {
		return fmt.Errorf("reload caddy: %w", err)
	}
	return nil
}

// Ports holds the host ports Caddy publishes.
type Ports struct{ HTTP, HTTPS int }

// Ensure starts the Caddy container if it is not running. The first start uses
// an empty config; Apply is expected to follow.
func (m *Manager) Ensure(ctx context.Context, ports Ports) error {
	if info, err := m.Docker.InspectContainer(ctx, Container); err == nil {
		if info.State.Running {
			return nil
		}
		_, err := m.Docker.Output(ctx, "start", Container)
		return err
	}
	if ports.HTTP == 0 {
		ports.HTTP = 80
	}
	if ports.HTTPS == 0 {
		ports.HTTPS = 443
	}
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(m.Dir, configName)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		b, _ := Build(nil)
		if err := writeAtomic(path, b); err != nil {
			return err
		}
	}
	_, err := m.Docker.Output(ctx, "run", "-d",
		"--name", Container,
		"--network", docker.Network,
		"--restart", "unless-stopped",
		"--label", docker.LabelManaged+"=true",
		"--label", docker.LabelRole+"=caddy",
		"-p", fmt.Sprintf("%d:80", ports.HTTP),
		"-p", fmt.Sprintf("%d:443", ports.HTTPS),
		"-p", fmt.Sprintf("%d:443/udp", ports.HTTPS),
		"-v", "huck-caddy-data:/data",
		"-v", "huck-caddy-config:/config",
		"-v", m.Dir+":/etc/huck:ro",
		Image, "caddy", "run", "--config", "/etc/huck/"+configName)
	return err
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
