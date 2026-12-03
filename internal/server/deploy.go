package server

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/docker"
	"github.com/gridcell/huck/internal/state"
)

// DeployRequest is sent by the CLI as request.json, the first entry of a tar
// stream on stdin. Asset files follow as assets/<index>/<path>.
type DeployRequest struct {
	Spec    *config.Spec      `json:"spec"`
	Release string            `json:"release"`
	Secrets map[string]string `json:"secrets"`
	GitSHA  string            `json:"git_sha"`
	Actor   string            `json:"actor"`
	Message string            `json:"message"`
}

// BuildImageRef is the local tag for an image streamed from the CLI.
func BuildImageRef(app, env, release string) string {
	return fmt.Sprintf("huck/%s-%s:%s", app, env, release)
}

// deployment is one run of the deploy pipeline (a deploy or a rollback).
type deployment struct {
	spec     *config.Spec
	release  string
	kind     string // deploy | rollback
	runHooks bool
	gitSHA   string
	actor    string
	message  string
}

// DeployFromStream reads a deploy request and assets from r and deploys.
func (s *Server) DeployFromStream(ctx context.Context, r io.Reader) error {
	tr := tar.NewReader(r)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "request.json" {
		return fmt.Errorf("bad deploy request stream (is the huck version on the server current?)")
	}
	var req DeployRequest
	if err := json.NewDecoder(tr).Decode(&req); err != nil {
		return fmt.Errorf("decode deploy request: %w", err)
	}
	sp := req.Spec
	if sp == nil {
		return errors.New("deploy request has no spec")
	}
	if err := sp.Validate(); err != nil {
		return err
	}
	if !releaseRe.MatchString(req.Release) {
		return fmt.Errorf("bad release id %q", req.Release)
	}

	lock, err := s.lock(sp.App, sp.Env, "deploy "+req.Release)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	// Unpack assets into the release directory.
	assetsDir := filepath.Join(s.releaseDir(sp.App, sp.Env, req.Release), "assets")
	if err := untar(tr, assetsDir, "assets/"); err != nil {
		return fmt.Errorf("receive assets: %w", err)
	}
	if len(req.Secrets) > 0 {
		cur, err := s.readSecrets(sp.App, sp.Env)
		if err != nil {
			return err
		}
		for k, v := range req.Secrets {
			cur[k] = v
		}
		if err := s.writeSecrets(sp.App, sp.Env, cur); err != nil {
			return err
		}
	}
	return s.run(ctx, &deployment{
		spec: sp, release: req.Release, kind: "deploy", runHooks: true,
		gitSHA: req.GitSHA, actor: req.Actor, message: req.Message,
	})
}

// untar extracts entries under prefix into dir, rejecting unsafe paths.
func untar(tr *tar.Reader, dir, prefix string) error {
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(hdr.Name, prefix)
		if name == hdr.Name || name == "" {
			continue
		}
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("unsafe path in archive: %s", hdr.Name)
		}
		target := filepath.Join(dir, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o777|0o400)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			f.Close()
			if err != nil {
				return err
			}
		}
	}
}

// run executes the pipeline with locking already held, recording history.
func (s *Server) run(ctx context.Context, d *deployment) error {
	sp := d.spec
	if err := s.Store.FailStaleDeploys(sp.App, sp.Env); err != nil {
		return err
	}
	logDir := filepath.Join(s.envDir(sp.App, sp.Env), "deploys")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return err
	}
	logPath := filepath.Join(logDir, fmt.Sprintf("%s-%s-%d.log", d.release, d.kind, time.Now().Unix()))
	logFile, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()
	origOut := s.Out
	s.Out = io.MultiWriter(origOut, logFile)
	s.Docker.Log = s.Out
	defer func() { s.Out = origOut; s.Docker.Log = origOut }()

	id, err := s.Store.StartDeploy(&state.Deploy{
		App: sp.App, Env: sp.Env, Release: d.release, Kind: d.kind, Image: sp.Image.Ref,
		GitSHA: d.gitSHA, Actor: d.actor, Message: d.message, Spec: sp, LogPath: logPath,
	})
	if err != nil {
		return err
	}
	start := time.Now()
	s.logf("==> %s %s-%s release %s (deploy #%d)", d.kind, sp.App, sp.Env, d.release, id)

	err = s.pipeline(ctx, d)
	if err != nil {
		s.logf("==> FAILED after %s: %v", time.Since(start).Round(time.Second), err)
		s.Store.FinishDeploy(id, "failed", firstLine(err.Error()))
		return Reported{err}
	}
	s.logf("==> %s-%s is live on release %s (%s)", sp.App, sp.Env, d.release, time.Since(start).Round(time.Second))
	s.Store.FinishDeploy(id, "success", "")
	if err := s.prune(ctx, sp.App, sp.Env); err != nil {
		s.logf("warning: prune: %v", err)
	}
	return nil
}

func (s *Server) pipeline(ctx context.Context, d *deployment) error {
	sp := d.spec
	if err := s.ensureInfra(ctx); err != nil {
		return err
	}

	// Secrets.
	secrets, err := s.readSecrets(sp.App, sp.Env)
	if err != nil {
		return err
	}
	var missing []string
	for _, n := range sp.RequiredSecrets() {
		if secrets[n] == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing secrets: %s. Set them in .env.%s, as environment variables in CI, or with `huck secrets set -e %s NAME=value`",
			strings.Join(missing, ", "), sp.Env, sp.Env)
	}

	// Image.
	image := sp.Image.Ref
	if sp.IsBuild() {
		if s.Docker.ImageID(ctx, image) == "" {
			return fmt.Errorf("image %s is not on the server", image)
		}
	} else if err := s.pull(ctx, sp, image, secrets); err != nil {
		return err
	}

	// Volumes and assets.
	if err := s.prepareVolumes(ctx, sp, image); err != nil {
		return err
	}
	if err := s.syncAssets(ctx, sp, d.release); err != nil {
		return err
	}

	envFile, err := s.writeAppEnv(sp, d.release, secrets)
	if err != nil {
		return err
	}

	// Pre-deploy hook.
	if d.runHooks && len(sp.Hooks.PreDeploy) > 0 {
		s.logf("--> running pre_deploy hook: %s", strings.Join(sp.Hooks.PreDeploy, " "))
		name := webName(sp.App, sp.Env, d.release) + "-hook"
		s.Docker.Remove(ctx, name)
		if err := s.Docker.Run(ctx, runArgs(containerOpts{
			spec: sp, release: d.release, name: name, role: "hook", envFile: envFile,
			image: image, command: sp.Hooks.PreDeploy, resources: sp.Resources, remove: true,
		})...); err != nil {
			return fmt.Errorf("pre_deploy hook failed: %w", err)
		}
	}

	oldWeb, oldWorkers, err := s.containers(ctx, sp.App, sp.Env)
	if err != nil {
		return err
	}
	oldWeb = exceptRelease(oldWeb, d.release)
	oldWorkers = exceptRelease(oldWorkers, d.release)

	if sp.Strategy == "recreate" {
		s.logf("--> stopping old containers (strategy: recreate)")
		if err := s.Docker.Stop(ctx, stopSecs(sp), names(append(oldWeb, oldWorkers...))...); err != nil {
			return err
		}
	}
	restoreOld := func() {
		if sp.Strategy == "recreate" {
			s.logf("--> restarting old containers")
			for _, c := range append(oldWeb, oldWorkers...) {
				s.Docker.Output(context.Background(), "start", c.Name)
			}
		}
	}

	// Start the new main container, or the workers of a workers-only app,
	// and wait until they are healthy. Nothing receives traffic yet.
	name := webName(sp.App, sp.Env, d.release)
	var started []string
	abort := func(err error) error {
		s.Docker.Remove(context.Background(), started...)
		restoreOld()
		return err
	}
	if sp.HasWeb() {
		s.Docker.Remove(ctx, name)
		s.logf("--> starting %s", name)
		if _, err := s.Docker.Output(ctx, runArgs(containerOpts{
			spec: sp, release: d.release, name: name, role: "web", envFile: envFile,
			image: image, command: sp.Command, resources: sp.Resources, detach: true,
		})...); err != nil {
			return abort(err)
		}
		started = append(started, name)
		s.logf("--> waiting for health check (timeout %s)", sp.Healthcheck.Timeout.D())
		if err := s.waitHealthy(ctx, sp, name); err != nil {
			return abort(err)
		}
	} else {
		ws, err := s.startWorkers(ctx, sp, d.release, envFile, image)
		started = append(started, ws...)
		if err != nil {
			return abort(err)
		}
		s.logf("--> checking that workers stay up")
		for _, wn := range ws {
			if err := s.waitHealthy(ctx, sp, wn); err != nil {
				return abort(fmt.Errorf("%s: %w", wn, err))
			}
		}
	}

	// Switch traffic.
	prev, err := s.Store.GetEnv(sp.App, sp.Env)
	if err != nil {
		return err
	}
	hash := ""
	if sp.BasicAuth != nil {
		h, err := bcrypt.GenerateFromPassword([]byte(secrets[sp.BasicAuth.PasswordSecret]), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		hash = string(h)
	}
	if err := s.Store.PutEnv(&state.Env{App: sp.App, Env: sp.Env, Release: d.release, Spec: sp, BasicHash: hash}); err != nil {
		return err
	}
	if err := s.switchTraffic(ctx, sp, secrets); err != nil {
		s.logf("--> traffic switch failed; reverting")
		if prev != nil {
			s.Store.PutEnv(prev)
		} else {
			s.Store.DeleteEnvOnly(sp.App, sp.Env)
		}
		s.applyRoutes(context.Background())
		return abort(err)
	}

	// Workers of apps with a main container start once it is live. A worker
	// that fails to start does not undo the deploy.
	if sp.HasWeb() {
		if _, err := s.startWorkers(ctx, sp, d.release, envFile, image); err != nil {
			s.logf("warning: %v", err)
		}
	}
	// Stop old workers while the old web containers drain.
	workersDone := make(chan struct{})
	go func() {
		defer close(workersDone)
		if len(oldWorkers) > 0 {
			s.logf("--> removing old workers")
			s.Docker.Stop(context.Background(), stopSecs(sp), names(oldWorkers)...)
			s.Docker.Remove(context.Background(), names(oldWorkers)...)
		}
	}()
	defer func() { <-workersDone }()

	if len(oldWeb) > 0 {
		if sp.Strategy == "rolling" && sp.Routed() {
			s.logf("--> draining old containers for %s", sp.Drain.D())
			select {
			case <-ctx.Done():
			case <-time.After(sp.Drain.D()):
			}
		}
		s.logf("--> removing old containers")
		s.Docker.Stop(context.Background(), stopSecs(sp), names(oldWeb)...)
		s.Docker.Remove(context.Background(), names(oldWeb)...)
	}
	return nil
}

// startWorkers starts the workers of a release and returns their names.
func (s *Server) startWorkers(ctx context.Context, sp *config.Spec, release, envFile, image string) ([]string, error) {
	var out []string
	for _, w := range sortedKeys(sp.Workers) {
		wn := workerName(sp.App, sp.Env, release, w)
		s.Docker.Remove(ctx, wn)
		s.logf("--> starting worker %s", wn)
		res := sp.Workers[w].Resources
		if res.Memory == "" && res.CPUs == "" {
			res = sp.Resources
		}
		if _, err := s.Docker.Output(ctx, runArgs(containerOpts{
			spec: sp, release: release, name: wn, role: "worker", worker: w, envFile: envFile,
			image: image, command: sp.Workers[w].Command, resources: res, detach: true,
		})...); err != nil {
			return out, fmt.Errorf("worker %s failed to start: %w", w, err)
		}
		out = append(out, wn)
	}
	return out, nil
}

// switchTraffic points routes at the new release and manages the tailnet sidecar.
func (s *Server) switchTraffic(ctx context.Context, sp *config.Spec, secrets map[string]string) error {
	if sp.Routed() {
		s.logf("--> switching traffic")
	}
	if err := s.applyRoutes(ctx); err != nil {
		return err
	}
	return s.ensureSidecar(ctx, sp, secrets)
}

// pull logs in to a private registry if needed and pulls the image.
func (s *Server) pull(ctx context.Context, sp *config.Spec, image string, secrets map[string]string) error {
	d := &docker.Client{Log: s.Out}
	if sp.Image.Username != "" {
		d.ConfigDir = filepath.Join(s.envDir(sp.App, sp.Env), "docker-config")
		host := strings.SplitN(sp.Image.Registry, "/", 2)[0]
		if !strings.ContainsAny(host, ".:") {
			host = "docker.io"
		}
		s.logf("--> logging in to %s as %s", host, sp.Image.Username)
		if err := d.RunIn(ctx, strings.NewReader(secrets[sp.Image.PasswordSecret]),
			"login", host, "-u", sp.Image.Username, "--password-stdin"); err != nil {
			return err
		}
	}
	s.logf("--> pulling %s", image)
	return d.Run(ctx, "pull", "-q", image)
}

// prepareVolumes creates missing volumes. A new volume is created through the
// app image first, so Docker copies the image's files and ownership at the
// mount path into it (the same thing that happens on first docker run).
func (s *Server) prepareVolumes(ctx context.Context, sp *config.Spec, image string) error {
	for _, name := range sortedKeys(sp.Volumes) {
		vol := volumeName(sp.App, sp.Env, name)
		if _, err := s.Docker.Output(ctx, "volume", "inspect", vol); err == nil {
			continue
		}
		s.logf("--> creating volume %s", vol)
		if err := s.Docker.EnsureVolume(ctx, vol, docker.LabelApp+"="+sp.App, docker.LabelEnv+"="+sp.Env); err != nil {
			return err
		}
		tmp := vol + "-prime"
		s.Docker.Remove(ctx, tmp)
		if _, err := s.Docker.Output(ctx, "create", "--name", tmp, "--entrypoint", "/huck-prime",
			"-v", vol+":"+sp.Volumes[name], image); err != nil {
			return fmt.Errorf("prime volume %s: %w", vol, err)
		}
		s.Docker.Remove(ctx, tmp)
	}
	return nil
}

// stopSecs is the grace period for docker stop, in whole seconds.
func stopSecs(sp *config.Spec) int {
	n := int(sp.StopTimeout.D().Seconds())
	if n < 1 {
		n = 1
	}
	return n
}

func exceptRelease(cs []docker.Container, release string) []docker.Container {
	var out []docker.Container
	for _, c := range cs {
		if c.Labels[docker.LabelRelease] != release {
			out = append(out, c)
		}
	}
	return out
}

func names(cs []docker.Container) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Name
	}
	return out
}
