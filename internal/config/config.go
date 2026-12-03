// Package config loads huck.yml and resolves it into one Spec per environment.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultFile is the config file name huck looks for.
const DefaultFile = "huck.yml"

// DefaultEnv is the environment used when -e is not given.
const DefaultEnv = "prod"

// Spec is the fully resolved configuration of one app environment.
// The CLI sends it to the server as JSON, and the server stores it with each deploy.
type Spec struct {
	App    string `yaml:"app" json:"app"`
	Env    string `yaml:"-" json:"env"`
	Server string `yaml:"server" json:"server"`
	Domain string `yaml:"domain,omitempty" json:"domain,omitempty"`
	Host   string `yaml:"host,omitempty" json:"host,omitempty"`
	// Port the app listens on inside the container.
	Port int `yaml:"port" json:"port,omitempty"`
	// Route is false for apps that take no web traffic (workers only).
	Route *bool `yaml:"route,omitempty" json:"route,omitempty"`

	Tailnet   *Tailnet   `yaml:"tailnet,omitempty" json:"tailnet,omitempty"`
	BasicAuth *BasicAuth `yaml:"basic_auth,omitempty" json:"basic_auth,omitempty"`

	Image       Image             `yaml:"image" json:"image"`
	Command     Command           `yaml:"command,omitempty" json:"command,omitempty"`
	Healthcheck Healthcheck       `yaml:"healthcheck" json:"healthcheck"`
	Restart     Restart           `yaml:"restart" json:"restart"`
	Resources   Resources         `yaml:"resources" json:"resources"`
	Strategy    string            `yaml:"strategy" json:"strategy"`
	Drain       Duration          `yaml:"drain" json:"drain"`
	StopTimeout Duration          `yaml:"stop_timeout" json:"stop_timeout"`
	Keep        int               `yaml:"keep_releases" json:"keep_releases"`
	Volumes     map[string]string `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Assets      []Asset           `yaml:"assets,omitempty" json:"assets,omitempty"`
	EnvVars     map[string]string `yaml:"env,omitempty" json:"env_vars,omitempty"`
	Secrets     []string          `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	Hooks       Hooks             `yaml:"hooks" json:"hooks"`
	Backup      *Backup           `yaml:"backup,omitempty" json:"backup,omitempty"`
	Workers     map[string]Worker `yaml:"workers,omitempty" json:"workers,omitempty"`
}

type Image struct {
	// Build is the Docker build context. Used when Registry is empty.
	Build      string `yaml:"build,omitempty" json:"build,omitempty"`
	Dockerfile string `yaml:"dockerfile,omitempty" json:"dockerfile,omitempty"`
	// Registry is an image reference without tag, for images pushed by CI.
	Registry string `yaml:"registry,omitempty" json:"registry,omitempty"`
	// Username and PasswordSecret are used for docker login to a private registry.
	Username       string `yaml:"username,omitempty" json:"username,omitempty"`
	PasswordSecret string `yaml:"password_secret,omitempty" json:"password_secret,omitempty"`
	// Ref is set by the CLI at deploy time: the exact image the server runs.
	Ref string `yaml:"-" json:"ref,omitempty"`
}

type Healthcheck struct {
	Path     string   `yaml:"path" json:"path"`
	Timeout  Duration `yaml:"timeout" json:"timeout"`
	Interval Duration `yaml:"interval" json:"interval"`
}

type Restart struct {
	// Attempts is the docker on-failure retry count. 0 means always restart.
	Attempts *int `yaml:"attempts" json:"attempts"`
}

// Policy returns the value for docker run --restart.
func (r Restart) Policy() string {
	if r.Attempts == nil || *r.Attempts == 0 {
		return "unless-stopped"
	}
	return fmt.Sprintf("on-failure:%d", *r.Attempts)
}

type Resources struct {
	Memory string `yaml:"memory" json:"memory,omitempty"`
	CPUs   string `yaml:"cpus" json:"cpus,omitempty"`
}

type Asset struct {
	Src    string `yaml:"src" json:"src"`
	Volume string `yaml:"volume" json:"volume"`
	Dest   string `yaml:"dest" json:"dest"`
	// Owner is "uid:gid" for copied files. Default: the owner of the volume root.
	Owner string `yaml:"owner,omitempty" json:"owner,omitempty"`
	// IsDir is set by the CLI when Src is a directory.
	IsDir bool `yaml:"-" json:"is_dir,omitempty"`
	// Mode is "seed" (copy only if missing) or "sync" (overwrite every deploy).
	Mode string `yaml:"mode" json:"mode"`
}

type Hooks struct {
	PreDeploy Command `yaml:"pre_deploy,omitempty" json:"pre_deploy,omitempty"`
}

type Worker struct {
	Command   Command   `yaml:"command,omitempty" json:"command"`
	Resources Resources `yaml:"resources" json:"resources"`
}

type Tailnet struct {
	Hostname string `yaml:"hostname" json:"hostname"`
	// AuthKeySecret names the secret holding the Tailscale auth key.
	AuthKeySecret string `yaml:"auth_key_secret" json:"auth_key_secret"`
}

type BasicAuth struct {
	User           string `yaml:"user" json:"user"`
	PasswordSecret string `yaml:"password_secret,omitempty" json:"password_secret"`
}

type Backup struct {
	Volumes  []string `yaml:"volumes,omitempty" json:"volumes"`
	Schedule string   `yaml:"schedule" json:"schedule,omitempty"`
	Keep     int      `yaml:"keep" json:"keep"`
	// Before runs inside the app container before the volume is archived.
	Before Command `yaml:"before,omitempty" json:"before,omitempty"`
	// Consistency is "none" (default) or "stop" (stop the app during the backup).
	Consistency string `yaml:"consistency" json:"consistency"`
	S3          *S3    `yaml:"s3,omitempty" json:"s3,omitempty"`
}

type S3 struct {
	Bucket   string `yaml:"bucket" json:"bucket"`
	Prefix   string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Endpoint string `yaml:"endpoint" json:"endpoint"`
	Region   string `yaml:"region,omitempty" json:"region,omitempty"`
	// Secrets holding the credentials.
	AccessKeySecret string `yaml:"access_key_secret" json:"access_key_secret"`
	SecretKeySecret string `yaml:"secret_key_secret" json:"secret_key_secret"`
}

// UnmarshalYAML accepts `tailnet: true`, `tailnet: false` or a mapping.
func (t *Tailnet) UnmarshalYAML(n *yaml.Node) error {
	type plain Tailnet
	return decodeBoolOrMap(n, (*plain)(t))
}

// UnmarshalYAML accepts `backup: true` (all volumes, defaults) or a mapping.
func (b *Backup) UnmarshalYAML(n *yaml.Node) error {
	type plain Backup
	return decodeBoolOrMap(n, (*plain)(b))
}

func decodeBoolOrMap(n *yaml.Node, v any) error {
	if n.Kind == yaml.ScalarNode && n.Tag == "!!bool" {
		return nil // true: defaults; false is handled before decoding (see dropFalse)
	}
	return n.Decode(v)
}

// Command is a container command. YAML accepts a string (run with sh -c) or a list (exec form).
type Command []string

func (c *Command) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Value == "" {
			*c = nil
			return nil
		}
		*c = Command{"sh", "-c", n.Value}
		return nil
	case yaml.SequenceNode:
		var s []string
		if err := n.Decode(&s); err != nil {
			return err
		}
		*c = s
		return nil
	}
	return fmt.Errorf("line %d: command must be a string or a list", n.Line)
}

// Duration is a time.Duration that reads "30s" style strings from YAML and JSON.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }
func (d Duration) D() time.Duration          { return time.Duration(d) }

// Name returns the container-safe "<app>-<env>" identifier.
func (s *Spec) Name() string { return s.App + "-" + s.Env }

// Routed reports whether the app takes web traffic.
func (s *Spec) Routed() bool { return s.Route == nil || *s.Route }

// HasWeb reports whether a main container runs. Apps with route: false and
// workers consist of the workers only.
func (s *Spec) HasWeb() bool { return s.Routed() || len(s.Workers) == 0 }

// IsBuild reports whether the image is built locally and streamed to the server.
func (s *Spec) IsBuild() bool { return s.Image.Registry == "" }

// RequiredSecrets returns every secret name the spec needs, including those
// referenced by tailnet, basic auth, registry and S3 settings.
func (s *Spec) RequiredSecrets() []string {
	set := map[string]bool{}
	for _, n := range s.Secrets {
		set[n] = true
	}
	if s.Tailnet != nil {
		set[s.Tailnet.AuthKeySecret] = true
	}
	if s.BasicAuth != nil {
		set[s.BasicAuth.PasswordSecret] = true
	}
	if s.Image.PasswordSecret != "" {
		set[s.Image.PasswordSecret] = true
	}
	if s.Backup != nil && s.Backup.S3 != nil {
		set[s.Backup.S3.AccessKeySecret] = true
		set[s.Backup.S3.SecretKeySecret] = true
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// AppSecrets returns the secrets passed into the app container as env vars.
// Secrets that only configure huck (tailnet key, registry password, S3 keys)
// are not passed in.
func (s *Spec) AppSecrets() []string { return s.Secrets }

// File is a parsed huck.yml with its environments.
type File struct {
	Path string
	Dir  string
	raw  map[string]any
	envs []string
}

// Load reads and parses a config file.
func Load(path string) (*File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s not found (run `huck init` to create it)", path)
		}
		return nil, err
	}
	var raw map[string]any
	if err := yaml.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if raw == nil {
		raw = map[string]any{}
	}
	abs, _ := filepath.Abs(path)
	f := &File{Path: path, Dir: filepath.Dir(abs), raw: raw}
	if envs, ok := raw["environments"].(map[string]any); ok && len(envs) > 0 {
		for name := range envs {
			f.envs = append(f.envs, name)
		}
		sort.Strings(f.envs)
	} else {
		f.envs = []string{DefaultEnv}
	}
	return f, nil
}

// Environments lists the environment names defined in the file.
func (f *File) Environments() []string { return f.envs }

// DefaultEnv returns "prod" if defined, or the only environment if there is one.
func (f *File) DefaultEnv() (string, error) {
	for _, e := range f.envs {
		if e == DefaultEnv {
			return e, nil
		}
	}
	if len(f.envs) == 1 {
		return f.envs[0], nil
	}
	return "", fmt.Errorf("no %q environment; choose one with -e (%s)", DefaultEnv, strings.Join(f.envs, ", "))
}

// Resolve merges the environment's overrides onto the top level, applies defaults and validates.
func (f *File) Resolve(env string) (*Spec, error) {
	if !contains(f.envs, env) {
		return nil, fmt.Errorf("environment %q is not defined in %s (have: %s)", env, f.Path, strings.Join(f.envs, ", "))
	}
	base := map[string]any{}
	for k, v := range f.raw {
		if k != "environments" {
			base[k] = v
		}
	}
	if envs, ok := f.raw["environments"].(map[string]any); ok {
		if over, ok := envs[env].(map[string]any); ok {
			base = merge(base, over)
		}
	}
	dropFalse(base, "tailnet", "backup", "basic_auth")

	b, err := yaml.Marshal(base)
	if err != nil {
		return nil, err
	}
	var s Spec
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s (environment %s): %w", f.Path, env, err)
	}
	s.Env = env
	applyDefaults(&s)
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("%s (environment %s): %w", f.Path, env, err)
	}
	return &s, nil
}

// merge deep-merges over onto base. Maps merge; everything else is replaced.
func merge(base, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		bm, ok1 := out[k].(map[string]any)
		om, ok2 := v.(map[string]any)
		if ok1 && ok2 {
			out[k] = merge(bm, om)
		} else {
			out[k] = v
		}
	}
	return out
}

// dropFalse removes keys set to false so `backup: false` in an environment disables the feature.
func dropFalse(m map[string]any, keys ...string) {
	for _, k := range keys {
		if b, ok := m[k].(bool); ok && !b {
			delete(m, k)
		}
	}
}

func applyDefaults(s *Spec) {
	// Tailnet apps are private: they only get a public host if one is set explicitly.
	if s.Host == "" && s.Domain != "" && s.Tailnet == nil {
		if s.Env == DefaultEnv {
			s.Host = s.App + "." + s.Domain
		} else {
			s.Host = s.Env + "." + s.App + "." + s.Domain
		}
	}
	if s.Tailnet != nil {
		if s.Tailnet.Hostname == "" {
			if s.Env == DefaultEnv {
				s.Tailnet.Hostname = s.App
			} else {
				s.Tailnet.Hostname = s.App + "-" + s.Env
			}
		}
		if s.Tailnet.AuthKeySecret == "" {
			s.Tailnet.AuthKeySecret = "TS_AUTHKEY"
		}
	}
	if s.IsBuild() {
		if s.Image.Build == "" {
			s.Image.Build = "."
		}
		if s.Image.Dockerfile == "" {
			s.Image.Dockerfile = "Dockerfile"
		}
	}
	if s.Healthcheck.Path == "" {
		s.Healthcheck.Path = "/"
	}
	if s.Healthcheck.Timeout == 0 {
		s.Healthcheck.Timeout = Duration(30 * time.Second)
	}
	if s.Healthcheck.Interval == 0 {
		s.Healthcheck.Interval = Duration(time.Second)
	}
	if s.Restart.Attempts == nil {
		n := 5
		s.Restart.Attempts = &n
	}
	if s.Strategy == "" {
		s.Strategy = "rolling"
	}
	if s.Drain == 0 {
		s.Drain = Duration(10 * time.Second)
	}
	if s.StopTimeout == 0 {
		s.StopTimeout = Duration(10 * time.Second)
	}
	if s.Keep == 0 {
		s.Keep = 5
	}
	for i := range s.Assets {
		if s.Assets[i].Mode == "" {
			s.Assets[i].Mode = "seed"
		}
		if s.Assets[i].Volume == "" && len(s.Volumes) == 1 {
			for v := range s.Volumes {
				s.Assets[i].Volume = v
			}
		}
	}
	if b := s.Backup; b != nil {
		if len(b.Volumes) == 0 {
			for v := range s.Volumes {
				b.Volumes = append(b.Volumes, v)
			}
			sort.Strings(b.Volumes)
		}
		if b.Keep == 0 {
			b.Keep = 7
		}
		if b.Consistency == "" {
			b.Consistency = "none"
		}
		if s3 := b.S3; s3 != nil {
			if s3.Endpoint == "" {
				s3.Endpoint = "s3.amazonaws.com"
			}
			if s3.AccessKeySecret == "" {
				s3.AccessKeySecret = "S3_ACCESS_KEY_ID"
			}
			if s3.SecretKeySecret == "" {
				s3.SecretKeySecret = "S3_SECRET_ACCESS_KEY"
			}
		}
	}
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Validate checks the resolved spec and returns the first problem found.
func (s *Spec) Validate() error {
	var errs []string
	add := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	if s.App == "" {
		add("app is required")
	} else if !nameRe.MatchString(s.App) {
		add("app %q must be lowercase letters, digits and dashes", s.App)
	}
	if !nameRe.MatchString(s.Env) {
		add("environment name %q must be lowercase letters, digits and dashes", s.Env)
	}
	if s.Server == "" {
		add("server is required (for example deploy@203.0.113.10, or local)")
	}
	if s.Routed() {
		if s.Port <= 0 || s.Port > 65535 {
			add("port is required: the port your app listens on inside the container (set route: false for apps with no web traffic)")
		}
		if s.Tailnet == nil && s.Host == "" {
			add("domain or host is required for public apps (or set tailnet: true)")
		}
	}
	if s.Tailnet != nil && !nameRe.MatchString(s.Tailnet.Hostname) {
		add("tailnet.hostname %q must be lowercase letters, digits and dashes", s.Tailnet.Hostname)
	}
	if s.BasicAuth != nil && (s.BasicAuth.User == "" || s.BasicAuth.PasswordSecret == "") {
		add("basic_auth needs user and password_secret")
	}
	if s.Image.Registry != "" && strings.Contains(lastSegment(s.Image.Registry), ":") {
		add("image.registry must not include a tag; pass the tag with `huck deploy --tag`")
	}
	if s.Image.Username != "" && s.Image.PasswordSecret == "" {
		add("image.password_secret is required when image.username is set")
	}
	if s.Strategy != "rolling" && s.Strategy != "recreate" {
		add("strategy must be rolling or recreate")
	}
	for name, path := range s.Volumes {
		if !nameRe.MatchString(name) {
			add("volume name %q must be lowercase letters, digits and dashes", name)
		}
		if !strings.HasPrefix(path, "/") {
			add("volume %s: mount path %q must be absolute", name, path)
		}
	}
	for i, a := range s.Assets {
		if a.Src == "" {
			add("assets[%d]: src is required", i)
		}
		if _, ok := s.Volumes[a.Volume]; !ok {
			add("assets[%d]: volume %q is not defined under volumes", i, a.Volume)
		}
		if a.Mode != "seed" && a.Mode != "sync" {
			add("assets[%d]: mode must be seed or sync", i)
		}
		if strings.Contains(a.Dest, "..") {
			add("assets[%d]: dest must not contain ..", i)
		}
	}
	for name := range s.Workers {
		if !nameRe.MatchString(name) {
			add("worker name %q must be lowercase letters, digits and dashes", name)
		}
		if len(s.Workers[name].Command) == 0 {
			add("workers.%s: command is required", name)
		}
	}
	for _, n := range s.RequiredSecrets() {
		if !envNameRe.MatchString(n) {
			add("secret name %q must be a valid environment variable name", n)
		}
	}
	for k := range s.EnvVars {
		if !envNameRe.MatchString(k) {
			add("env name %q is not a valid environment variable name", k)
		}
	}
	if b := s.Backup; b != nil {
		if len(b.Volumes) == 0 {
			add("backup: no volumes to back up")
		}
		for _, v := range b.Volumes {
			if _, ok := s.Volumes[v]; !ok {
				add("backup: volume %q is not defined under volumes", v)
			}
		}
		if b.Consistency != "none" && b.Consistency != "stop" {
			add("backup.consistency must be none or stop")
		}
		if b.S3 != nil && b.S3.Bucket == "" {
			add("backup.s3.bucket is required")
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func lastSegment(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ReadDotenv parses a KEY=VALUE file. Missing files return an empty map.
func ReadDotenv(path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out, sc.Err()
}
