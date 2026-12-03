package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, yml string) *File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "huck.yml")
	if err := os.WriteFile(p, []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestMinimalDefaults(t *testing.T) {
	f := load(t, "app: blog\nserver: deploy@host\ndomain: example.com\nport: 8080\n")
	env, err := f.DefaultEnv()
	if err != nil || env != "prod" {
		t.Fatalf("default env = %q, %v", env, err)
	}
	s, err := f.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if s.Host != "blog.example.com" {
		t.Errorf("host = %q", s.Host)
	}
	if !s.IsBuild() || s.Image.Build != "." || s.Image.Dockerfile != "Dockerfile" {
		t.Errorf("image = %+v", s.Image)
	}
	if s.Restart.Policy() != "on-failure:5" {
		t.Errorf("restart = %q", s.Restart.Policy())
	}
	if s.Healthcheck.Path != "/" || s.Healthcheck.Timeout.D() != 30*time.Second {
		t.Errorf("healthcheck = %+v", s.Healthcheck)
	}
	if s.Strategy != "rolling" || s.Keep != 5 {
		t.Errorf("strategy=%q keep=%d", s.Strategy, s.Keep)
	}
}

const full = `
app: blog
server: deploy@host
domain: example.com
port: 8080
volumes:
  data: /app/data
assets:
  - src: seed/app.db
    dest: app.db
secrets: [SESSION_KEY]
backup:
  schedule: daily
  s3:
    bucket: backups
hooks:
  pre_deploy: ./bin/migrate
workers:
  jobs:
    command: [./bin/worker, --queue, default]
environments:
  prod: {}
  dev:
    basic_auth:
      user: team
      password_secret: DEV_PASSWORD
    resources:
      memory: 256m
    backup: false
  internal:
    tailnet: true
    restart:
      attempts: 0
`

func TestEnvironments(t *testing.T) {
	f := load(t, full)
	if got := strings.Join(f.Environments(), ","); got != "dev,internal,prod" {
		t.Fatalf("envs = %s", got)
	}

	prod, err := f.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if prod.Backup == nil || prod.Backup.Keep != 7 || prod.Backup.Volumes[0] != "data" {
		t.Errorf("prod backup = %+v", prod.Backup)
	}
	if prod.Backup.S3.Endpoint != "s3.amazonaws.com" {
		t.Errorf("s3 endpoint = %q", prod.Backup.S3.Endpoint)
	}
	if prod.Assets[0].Volume != "data" || prod.Assets[0].Mode != "seed" {
		t.Errorf("asset = %+v", prod.Assets[0])
	}
	if strings.Join(prod.Hooks.PreDeploy, " ") != "sh -c ./bin/migrate" {
		t.Errorf("hook = %q", prod.Hooks.PreDeploy)
	}
	if strings.Join(prod.Workers["jobs"].Command, " ") != "./bin/worker --queue default" {
		t.Errorf("worker = %q", prod.Workers["jobs"].Command)
	}

	dev, err := f.Resolve("dev")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Host != "dev.blog.example.com" {
		t.Errorf("dev host = %q", dev.Host)
	}
	if dev.Backup != nil {
		t.Errorf("dev backup should be disabled")
	}
	if dev.Resources.Memory != "256m" || dev.BasicAuth.User != "team" {
		t.Errorf("dev overrides not applied: %+v %+v", dev.Resources, dev.BasicAuth)
	}
	want := "DEV_PASSWORD,SESSION_KEY"
	if got := strings.Join(dev.RequiredSecrets(), ","); got != want {
		t.Errorf("dev secrets = %s, want %s", got, want)
	}

	in, err := f.Resolve("internal")
	if err != nil {
		t.Fatal(err)
	}
	if in.Tailnet == nil || in.Tailnet.Hostname != "blog-internal" || in.Tailnet.AuthKeySecret != "TS_AUTHKEY" {
		t.Errorf("tailnet = %+v", in.Tailnet)
	}
	if in.Host != "" {
		t.Errorf("tailnet env should have no public host, got %q", in.Host)
	}
	if in.Restart.Policy() != "unless-stopped" {
		t.Errorf("restart = %q", in.Restart.Policy())
	}

	if _, err := f.Resolve("staging"); err == nil {
		t.Error("expected error for undefined environment")
	}
}

func TestTailnetOnlyNeedsNoDomain(t *testing.T) {
	f := load(t, "app: wiki\nserver: local\nport: 3000\ntailnet: true\n")
	s, err := f.Resolve("prod")
	if err != nil {
		t.Fatal(err)
	}
	if s.Tailnet.Hostname != "wiki" || s.Host != "" {
		t.Errorf("tailnet=%+v host=%q", s.Tailnet, s.Host)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"port is required":       "app: blog\nserver: x\ndomain: e.com\n",
		"domain or host":         "app: blog\nserver: x\nport: 80\n",
		"must not include a tag": "app: blog\nserver: x\ndomain: e.com\nport: 80\nimage:\n  registry: ghcr.io/me/blog:latest\n",
		"not defined under":      "app: blog\nserver: x\ndomain: e.com\nport: 80\nassets:\n  - src: a\n    volume: nope\n",
		"field nope not found":   "app: blog\nserver: x\ndomain: e.com\nport: 80\nnope: 1\n",
		"lowercase":              "app: Blog\nserver: x\ndomain: e.com\nport: 80\n",
	}
	for want, yml := range cases {
		_, err := load(t, yml).Resolve("prod")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %q, got %v", want, err)
		}
	}
	// Workers-only app needs no port or domain.
	if _, err := load(t, "app: q\nserver: x\nroute: false\nworkers:\n  w:\n    command: run\n").Resolve("prod"); err != nil {
		t.Errorf("worker-only app: %v", err)
	}
}

func TestDotenv(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(p, []byte("# c\nA=1\nexport B=\"two words\"\nC='x=y'\n"), 0o600)
	m, err := ReadDotenv(p)
	if err != nil {
		t.Fatal(err)
	}
	if m["A"] != "1" || m["B"] != "two words" || m["C"] != "x=y" {
		t.Errorf("got %v", m)
	}
}
