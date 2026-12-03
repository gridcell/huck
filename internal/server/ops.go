package server

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/gridcell/huck/internal/docker"
	"github.com/gridcell/huck/internal/state"
)

// Rollback redeploys an earlier release. An empty target means the release
// before the live one. Hooks are not run. The rollback gets a new release id
// that reuses the old image, config and assets.
func (s *Server) Rollback(ctx context.Context, app, env, target, actor string) error {
	lock, err := s.lock(app, env, "rollback")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	cur, err := s.mustEnv(app, env)
	if err != nil {
		return err
	}
	if target == "" {
		rels, err := s.Store.Releases(app, env)
		if err != nil {
			return err
		}
		for _, r := range rels {
			if r != cur.Release {
				target = r
				break
			}
		}
		if target == "" {
			return fmt.Errorf("%s-%s has no earlier release to roll back to", app, env)
		}
	}
	return s.replay(ctx, app, env, target, "rollback", actor, "rollback to "+target)
}

// Redeploy recreates the live release's containers, for example to apply
// changed secrets. Hooks are not run.
func (s *Server) Redeploy(ctx context.Context, app, env, actor string) error {
	lock, err := s.lock(app, env, "redeploy")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	cur, err := s.mustEnv(app, env)
	if err != nil {
		return err
	}
	return s.replay(ctx, app, env, cur.Release, "redeploy", actor, "redeploy of "+cur.Release)
}

func (s *Server) replay(ctx context.Context, app, env, from, kind, actor, msg string) error {
	old, err := s.Store.SuccessfulRelease(app, env, from)
	if err != nil {
		return err
	}
	release := NewRelease()
	if release <= from {
		// Two operations in the same second: wait for a fresh id.
		time.Sleep(time.Second)
		release = NewRelease()
	}
	src := filepath.Join(s.releaseDir(app, env, from), "assets")
	if _, err := os.Stat(src); err == nil {
		dst := filepath.Join(s.releaseDir(app, env, release), "assets")
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if out, err := exec.Command("cp", "-a", src, dst).CombinedOutput(); err != nil {
			return fmt.Errorf("copy assets of %s: %s", from, out)
		}
	}
	if s.Docker.ImageID(ctx, old.Spec.Image.Ref) == "" && old.Spec.IsBuild() {
		return fmt.Errorf("image %s of release %s was pruned; deploy that commit again instead", old.Spec.Image.Ref, from)
	}
	return s.run(ctx, &deployment{spec: old.Spec, release: release, kind: kind, gitSHA: old.GitSHA, actor: actor, message: msg})
}

// ContainerStatus describes one running container of an environment.
type ContainerStatus struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	Worker   string `json:"worker,omitempty"`
	State    string `json:"state"`
	Status   string `json:"status"`
	Restarts int    `json:"restarts"`
}

// EnvStatus is the status of one deployed environment.
type EnvStatus struct {
	App        string            `json:"app"`
	Env        string            `json:"env"`
	Release    string            `json:"release"`
	URL        string            `json:"url,omitempty"`
	Tailnet    string            `json:"tailnet,omitempty"`
	Health     string            `json:"health"` // healthy | degraded | down
	Containers []ContainerStatus `json:"containers"`
	UpdatedAt  time.Time         `json:"updated_at"`
	LastDeploy *state.Deploy     `json:"last_deploy,omitempty"`
}

// Status returns the status of every environment, or those of one app.
func (s *Server) Status(ctx context.Context, app string) ([]EnvStatus, error) {
	envs, err := s.Store.Envs(app)
	if err != nil {
		return nil, err
	}
	var out []EnvStatus
	for _, e := range envs {
		st := EnvStatus{App: e.App, Env: e.Env, Release: e.Release, UpdatedAt: e.UpdatedAt}
		if e.Spec.Host != "" && e.Spec.Routed() {
			st.URL = "https://" + e.Spec.Host
		}
		if e.Spec.Tailnet != nil {
			st.Tailnet = e.Spec.Tailnet.Hostname
		}
		all, err := s.Docker.List(ctx, docker.LabelApp+"="+e.App, docker.LabelEnv+"="+e.Env)
		if err != nil {
			return nil, err
		}
		running, total := 0, 0
		for _, c := range all {
			role := c.Labels[docker.LabelRole]
			if role != "web" && role != "worker" && role != "sidecar" {
				continue
			}
			cs := ContainerStatus{Name: c.Name, Role: role, Worker: c.Labels[docker.LabelWorker], State: c.State, Status: c.Status}
			if info, err := s.Docker.InspectContainer(ctx, c.Name); err == nil {
				cs.Restarts = info.RestartCount
			}
			st.Containers = append(st.Containers, cs)
			total++
			if c.State == "running" {
				running++
			}
		}
		sort.Slice(st.Containers, func(i, j int) bool { return st.Containers[i].Name < st.Containers[j].Name })
		switch {
		case total > 0 && running == total:
			st.Health = "healthy"
		case running > 0:
			st.Health = "degraded"
		default:
			st.Health = "down"
		}
		if h, err := s.Store.History(e.App, e.Env, 1); err == nil && len(h) > 0 {
			st.LastDeploy = h[0]
		}
		out = append(out, st)
	}
	return out, nil
}

// container finds the live web container, or a worker's container.
func (s *Server) container(ctx context.Context, app, env, worker string) (string, error) {
	e, err := s.mustEnv(app, env)
	if err != nil {
		return "", err
	}
	if worker != "" {
		if _, ok := e.Spec.Workers[worker]; !ok {
			return "", fmt.Errorf("%s-%s has no worker %q", app, env, worker)
		}
		return workerName(app, env, e.Release, worker), nil
	}
	if !e.Spec.HasWeb() {
		return "", fmt.Errorf("%s-%s has only workers; choose one with --worker (%s)", app, env, strings.Join(sortedKeys(e.Spec.Workers), ", "))
	}
	return webName(app, env, e.Release), nil
}

// LogsArgs returns docker logs arguments for an environment's container.
func (s *Server) LogsArgs(ctx context.Context, app, env, worker string, follow bool, tail int, since string) ([]string, error) {
	name, err := s.container(ctx, app, env, worker)
	if err != nil {
		return nil, err
	}
	args := []string{"logs", "--tail", fmt.Sprint(tail), "--timestamps"}
	if follow {
		args = append(args, "-f")
	}
	if since != "" {
		args = append(args, "--since", since)
	}
	return append(args, name), nil
}

// ExecDocker replaces the current process with docker (for logs, exec and run).
func ExecDocker(args []string) error {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return err
	}
	return syscall.Exec(bin, append([]string{"docker"}, args...), os.Environ())
}

// IsTTY reports whether stdin is a terminal.
func IsTTY() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

// ExecArgs returns docker exec arguments for running a command in a live container.
func (s *Server) ExecArgs(ctx context.Context, app, env, worker string, cmd []string) ([]string, error) {
	name, err := s.container(ctx, app, env, worker)
	if err != nil {
		return nil, err
	}
	args := []string{"exec", "-i"}
	if IsTTY() {
		args = append(args, "-t")
	}
	return append(append(args, name), cmd...), nil
}

// RunArgs returns docker run arguments for a one-off container with the app's
// image, env and volumes.
func (s *Server) RunArgs(ctx context.Context, app, env string, cmd []string) ([]string, error) {
	e, err := s.mustEnv(app, env)
	if err != nil {
		return nil, err
	}
	envFile := filepath.Join(s.releaseDir(app, env, e.Release), "app.env")
	args := runArgs(containerOpts{
		spec: e.Spec, release: e.Release, name: fmt.Sprintf("%s-%s-run-%d", app, env, time.Now().Unix()),
		role: "run", envFile: envFile, image: e.Spec.Image.Ref, command: cmd, resources: e.Spec.Resources,
		remove: true,
	})
	// Insert -i/-t after "run".
	flags := []string{"-i"}
	if IsTTY() {
		flags = append(flags, "-t")
	}
	return append(append([]string{"run"}, flags...), args[1:]...), nil
}

// SecretsSet merges values into an environment's secrets.
func (s *Server) SecretsSet(app, env string, values map[string]string) error {
	cur, err := s.readSecrets(app, env)
	if err != nil {
		return err
	}
	for k, v := range values {
		cur[k] = v
	}
	return s.writeSecrets(app, env, cur)
}

// SecretsUnset removes secrets.
func (s *Server) SecretsUnset(app, env string, keys []string) error {
	cur, err := s.readSecrets(app, env)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if _, ok := cur[k]; !ok {
			return fmt.Errorf("secret %s is not set", k)
		}
		delete(cur, k)
	}
	return s.writeSecrets(app, env, cur)
}

// SecretNames lists the names of an environment's secrets.
func (s *Server) SecretNames(app, env string) ([]string, error) {
	cur, err := s.readSecrets(app, env)
	if err != nil {
		return nil, err
	}
	return sortedKeys(cur), nil
}

// Restart restarts the live containers of an environment.
func (s *Server) Restart(ctx context.Context, app, env string) error {
	web, workers, err := s.containers(ctx, app, env)
	if err != nil {
		return err
	}
	all := names(append(web, workers...))
	if len(all) == 0 {
		return fmt.Errorf("%s-%s has no containers", app, env)
	}
	s.logf("restarting %s", strings.Join(all, ", "))
	_, err = s.Docker.Output(ctx, append([]string{"restart", "-t", "10"}, all...)...)
	return err
}

// Destroy removes an environment's containers and routes. With volumes it
// also deletes its data, secrets and Tailscale state. Backups are kept.
func (s *Server) Destroy(ctx context.Context, app, env string, volumes bool) error {
	lock, err := s.lock(app, env, "destroy")
	if err != nil {
		return err
	}
	defer lock.Unlock()
	all, err := s.Docker.List(ctx, docker.LabelApp+"="+app, docker.LabelEnv+"="+env)
	if err != nil {
		return err
	}
	if len(all) > 0 {
		s.logf("--> removing containers: %s", strings.Join(names(all), ", "))
		if err := s.Docker.Remove(ctx, names(all)...); err != nil {
			return err
		}
	}
	if err := s.Store.DeleteEnvOnly(app, env); err != nil {
		return err
	}
	s.logf("--> removing routes")
	if err := s.applyRoutes(ctx); err != nil {
		return err
	}
	if imgs, err := s.Docker.Output(ctx, "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=huck/"+app+"-"+env); err == nil && imgs != "" {
		s.Docker.Output(ctx, append([]string{"rmi"}, strings.Fields(imgs)...)...)
	}
	if !volumes {
		s.logf("volumes, secrets and backups were kept. Use --volumes to delete volumes and secrets.")
		return nil
	}
	vols, err := s.Docker.Output(ctx, "volume", "ls", "-q", "--filter", "label="+docker.LabelApp+"="+app, "--filter", "label="+docker.LabelEnv+"="+env)
	if err != nil {
		return err
	}
	toRemove := strings.Fields(vols)
	toRemove = append(toRemove, "huck-ts-"+app+"-"+env)
	s.logf("--> removing volumes: %s", strings.Join(toRemove, ", "))
	for _, v := range toRemove {
		s.Docker.Output(ctx, "volume", "rm", "-f", v)
	}
	if err := s.Store.DeleteEnv(app, env); err != nil {
		return err
	}
	if err := os.RemoveAll(s.envDir(app, env)); err != nil {
		return err
	}
	s.logf("backups were kept in %s", s.backupDir(app, env))
	return nil
}

// historyLimit is how many deploy records are kept per environment.
const historyLimit = 100

// prune removes images, release directories and history beyond retention.
func (s *Server) prune(ctx context.Context, app, env string) error {
	cur, err := s.mustEnv(app, env)
	if err != nil {
		return err
	}
	keep := cur.Spec.Keep
	hist, err := s.Store.History(app, env, historyLimit)
	if err != nil {
		return err
	}
	keepReleases := map[string]bool{cur.Release: true}
	keepImages := map[string]bool{cur.Spec.Image.Ref: true}
	var dropImages []string
	n := 0
	seen := map[string]bool{}
	for _, d := range hist {
		if d.Status != "success" || seen[d.Release] {
			continue
		}
		seen[d.Release] = true
		if n < keep {
			keepReleases[d.Release] = true
			keepImages[d.Spec.Image.Ref] = true
			n++
		} else {
			dropImages = append(dropImages, d.Spec.Image.Ref)
		}
	}
	// Local build images.
	if imgs, err := s.Docker.Output(ctx, "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=huck/"+app+"-"+env); err == nil {
		dropImages = append(dropImages, strings.Fields(imgs)...)
	}
	removed := map[string]bool{}
	for _, img := range dropImages {
		if img == "" || keepImages[img] || removed[img] {
			continue
		}
		removed[img] = true
		if _, err := s.Docker.Output(ctx, "rmi", img); err == nil {
			s.logf("pruned image %s", img)
		}
	}
	// Release directories.
	relDir := filepath.Join(s.envDir(app, env), "releases")
	entries, _ := os.ReadDir(relDir)
	for _, e := range entries {
		if !keepReleases[e.Name()] && !s.isRunning(app, env, e.Name()) {
			os.RemoveAll(filepath.Join(relDir, e.Name()))
		}
	}
	// History and logs.
	logs, err := s.Store.PruneHistory(app, env, historyLimit)
	if err != nil {
		return err
	}
	for _, l := range logs {
		os.Remove(l)
	}
	return nil
}

func (s *Server) isRunning(app, env, release string) bool {
	cs, err := s.Docker.List(context.Background(), docker.LabelApp+"="+app, docker.LabelEnv+"="+env, docker.LabelRelease+"="+release)
	return err == nil && len(cs) > 0
}

// Prune runs prune for every environment and removes dangling images.
func (s *Server) Prune(ctx context.Context) error {
	envs, err := s.Store.Envs("")
	if err != nil {
		return err
	}
	for _, e := range envs {
		if err := s.prune(ctx, e.App, e.Env); err != nil {
			s.logf("warning: %s-%s: %v", e.App, e.Env, err)
		}
	}
	out, err := s.Docker.Output(ctx, "image", "prune", "-f")
	if err == nil && out != "" {
		s.logf("%s", out)
	}
	return nil
}
