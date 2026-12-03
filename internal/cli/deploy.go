package cli

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/remote"
	"github.com/gridcell/huck/internal/server"
)

func deployCmd() *cobra.Command {
	var tag, message, binary string
	cmd := &cobra.Command{
		Use:   "deploy",
		Short: "Build or pull the image and deploy it",
		Long: `Deploy the app to the selected environment.

With image.build (the default), the image is built locally and streamed to the
server over SSH. With image.registry, the server pulls <registry>:<tag>; the tag
defaults to the current git commit SHA.

Secrets listed in huck.yml are read from environment variables first, then from
.env.<environment> next to huck.yml. Secrets already on the server are kept.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f, sp, err := project()
			if err != nil {
				return err
			}
			t, err := remote.New(sp.Server)
			if err != nil {
				return err
			}
			return deploy(f, sp, t, tag, message, binary)
		},
	}
	cmd.Flags().StringVar(&tag, "tag", "", "image tag to pull (registry mode; default: git commit SHA)")
	cmd.Flags().StringVarP(&message, "message", "m", "", "note stored with the deploy (default: last commit subject)")
	cmd.Flags().StringVar(&binary, "binary", "", "huck binary to install on the server (for cross-platform dev builds)")
	return cmd
}

func deploy(f *config.File, sp *config.Spec, t *remote.Target, tag, message, binary string) error {
	start := time.Now()
	secrets, err := localSecrets(f, sp)
	if err != nil {
		return err
	}
	info, err := ensureBinary(t, binary)
	if err != nil {
		return err
	}
	release := server.NewRelease()
	gitSHA := git(f.Dir, "rev-parse", "HEAD")
	if message == "" {
		message = git(f.Dir, "log", "-1", "--format=%s")
	}

	if sp.IsBuild() {
		sp.Image.Ref = server.BuildImageRef(sp.App, sp.Env, release)
		if err := buildAndShip(f, sp, t, info.Arch); err != nil {
			return err
		}
	} else {
		if tag == "" {
			tag = os.Getenv("HUCK_IMAGE_TAG")
		}
		if tag == "" {
			tag = gitSHA
		}
		if tag == "" {
			return errors.New("no image tag: pass --tag (or run inside a git repository to use the commit SHA)")
		}
		sp.Image.Ref = sp.Image.Registry + ":" + tag
	}

	req := server.DeployRequest{
		Spec: sp, Release: release, Secrets: secrets,
		GitSHA: gitSHA, Actor: actor(f.Dir), Message: message,
	}
	cmd := t.Huck(false, "deploy")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	werr := writeDeployStream(stdin, f.Dir, &req)
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		return err
	}
	if werr != nil {
		return werr
	}
	fmt.Printf("done in %s\n", time.Since(start).Round(time.Second))
	return nil
}

// localSecrets collects secret values from the environment and .env.<env>.
func localSecrets(f *config.File, sp *config.Spec) (map[string]string, error) {
	dot, err := config.ReadDotenv(filepath.Join(f.Dir, ".env."+sp.Env))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, name := range sp.RequiredSecrets() {
		if v, ok := os.LookupEnv(name); ok && v != "" {
			out[name] = v
		} else if v := dot[name]; v != "" {
			out[name] = v
		}
	}
	return out, nil
}

// buildAndShip builds the image locally and loads it on the server, skipping
// the upload when the server already has an identical image.
func buildAndShip(f *config.File, sp *config.Spec, t *remote.Target, arch string) error {
	ctxDir := filepath.Join(f.Dir, sp.Image.Build)
	dockerfile := filepath.Join(ctxDir, sp.Image.Dockerfile)
	fmt.Printf("--> building %s for linux/%s\n", sp.Image.Ref, arch)
	build := exec.Command("docker", "build", "--platform", "linux/"+arch, "-t", sp.Image.Ref, "-f", dockerfile, ctxDir)
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		if hint := emulationHint(arch); hint != "" {
			return fmt.Errorf("docker build failed: %w\n%s", err, hint)
		}
		return fmt.Errorf("docker build failed: %w", err)
	}
	idOut, err := exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", sp.Image.Ref).Output()
	if err != nil {
		return fmt.Errorf("inspect built image: %w", err)
	}
	id := strings.TrimSpace(string(idOut))

	if t.Local() {
		return nil // same Docker daemon
	}
	// If the server has this exact image, just tag it.
	if err := t.Huck(false, "image-tag", "--id", id, "--ref", sp.Image.Ref).Run(); err == nil {
		fmt.Println("--> server already has this image")
		return nil
	}
	fmt.Println("--> uploading image to the server")
	save := exec.Command("docker", "save", sp.Image.Ref)
	out, err := save.StdoutPipe()
	if err != nil {
		return err
	}
	save.Stderr = os.Stderr
	load := t.Huck(false, "image-load")
	load.Stdout, load.Stderr = os.Stdout, os.Stderr
	in, err := load.StdinPipe()
	if err != nil {
		return err
	}
	if err := save.Start(); err != nil {
		return err
	}
	if err := load.Start(); err != nil {
		return err
	}
	pr := &progress{total: imageSize(sp.Image.Ref)}
	zw, _ := gzip.NewWriterLevel(in, gzip.BestSpeed)
	_, cerr := io.Copy(zw, io.TeeReader(out, pr))
	zw.Close()
	in.Close()
	pr.done()
	serr := save.Wait()
	lerr := load.Wait()
	return errors.Join(cerr, serr, lerr)
}

func imageSize(ref string) int64 {
	out, err := exec.Command("docker", "image", "inspect", "--format", "{{.Size}}", ref).Output()
	if err != nil {
		return 0
	}
	var n int64
	fmt.Sscan(strings.TrimSpace(string(out)), &n)
	return n
}

// progress prints upload progress at most once per second.
type progress struct {
	total, n int64
	last     time.Time
}

func (p *progress) Write(b []byte) (int, error) {
	p.n += int64(len(b))
	if time.Since(p.last) > time.Second {
		p.last = time.Now()
		if p.total > 0 {
			fmt.Printf("\r    %d / %d MB", p.n>>20, p.total>>20)
		} else {
			fmt.Printf("\r    %d MB", p.n>>20)
		}
	}
	return len(b), nil
}

func (p *progress) done() { fmt.Printf("\r    %d MB sent        \n", p.n>>20) }

// writeDeployStream writes request.json and the assets as a tar stream.
// Each asset is normalized to a directory tree: req.Spec.Assets[i].Dest is
// rewritten to the target directory inside the volume.
func writeDeployStream(w io.Writer, dir string, req *server.DeployRequest) error {
	tw := tar.NewWriter(w)
	type file struct{ local, name string }
	var files []file
	for i := range req.Spec.Assets {
		a := &req.Spec.Assets[i]
		src := filepath.Join(dir, a.Src)
		fi, err := os.Stat(src)
		if err != nil {
			return fmt.Errorf("asset %s: %w", a.Src, err)
		}
		prefix := fmt.Sprintf("assets/%d/", i)
		dest := strings.TrimPrefix(a.Dest, "/")
		if fi.IsDir() {
			a.IsDir = true
			a.Dest = strings.TrimSuffix(dest, "/")
			err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				if !d.Type().IsRegular() {
					return nil
				}
				rel, _ := filepath.Rel(src, p)
				files = append(files, file{p, prefix + filepath.ToSlash(rel)})
				return nil
			})
			if err != nil {
				return err
			}
			continue
		}
		name := filepath.Base(src)
		switch {
		case dest == "":
			a.Dest = ""
		case strings.HasSuffix(dest, "/"):
			a.Dest = strings.TrimSuffix(dest, "/")
		default:
			a.Dest = strings.Trim(path.Dir(dest), ".")
			name = path.Base(dest)
		}
		files = append(files, file{src, prefix + name})
	}

	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "request.json", Mode: 0o600, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(b); err != nil {
		return err
	}
	for _, f := range files {
		if err := addFile(tw, f.local, f.name); err != nil {
			return err
		}
	}
	return tw.Close()
}

func addFile(tw *tar.Writer, local, name string) error {
	fh, err := os.Open(local)
	if err != nil {
		return err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: int64(fi.Mode().Perm()), Size: fi.Size(), Typeflag: tar.TypeReg, ModTime: fi.ModTime()}); err != nil {
		return err
	}
	_, err = io.Copy(tw, fh)
	return err
}

func git(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// actor describes who is deploying, for the history.
func actor(dir string) string {
	if a := os.Getenv("GITHUB_ACTOR"); a != "" {
		return a + " (GitHub Actions)"
	}
	if n := git(dir, "config", "user.name"); n != "" {
		return n
	}
	return os.Getenv("USER")
}

// emulationHint explains a cross-architecture build failure on a Linux machine
// with no QEMU emulator registered for the server architecture. Docker
// Desktop (macOS, Windows) includes emulation, so it gets no hint.
func emulationHint(arch string) string {
	if runtime.GOOS != "linux" || arch == runtime.GOARCH {
		return ""
	}
	qemu := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[arch]
	if qemu == "" {
		return ""
	}
	if _, err := os.Stat("/proc/sys/fs/binfmt_misc/qemu-" + qemu); err == nil {
		return ""
	}
	return fmt.Sprintf("The server is linux/%s and this machine is linux/%s, and no QEMU emulator for %s is registered,\n"+
		"so Docker cannot run the image's RUN steps (\"exec format error\"). Install emulation once with:\n"+
		"  docker run --privileged --rm tonistiigi/binfmt --install %s\n"+
		"This lasts until the next reboot. For a permanent setup, install your distribution's qemu-user-static package.",
		arch, runtime.GOARCH, arch, arch)
}
