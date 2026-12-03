// Package cli defines the huck command-line interface.
package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/gridcell/huck/internal/config"
	"github.com/gridcell/huck/internal/remote"
	"github.com/gridcell/huck/internal/server"
)

// Set with -ldflags at release time.
var (
	Version     = "dev"
	ReleaseRepo = "gridcell/huck"
)

type globals struct {
	config string
	env    string
	server string
}

var g globals

// Execute runs the CLI.
func Execute() {
	root := &cobra.Command{
		Use:           "huck",
		Short:         "Deploy containerized apps to your own server",
		Long:          "huck deploys Docker containers to a single server, with Caddy for routing and HTTPS.\nConfig lives in huck.yml. Run `huck init` to create one.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version,
	}
	root.PersistentFlags().StringVarP(&g.config, "config", "c", config.DefaultFile, "config file")
	root.PersistentFlags().StringVarP(&g.env, "env", "e", "", "environment (default: prod, or the only one defined)")
	root.PersistentFlags().StringVar(&g.server, "server", "", "override the server from the config file")

	root.AddCommand(
		initCmd(), setupCmd(), deployCmd(), rollbackCmd(), redeployCmd(),
		statusCmd(), historyCmd(), logsCmd(), execCmd(), runCmd(), restartCmd(),
		secretsCmd(), backupCmd(), destroyCmd(), pruneCmd(), uiCmd(), configCmd(),
		serverCmd(),
	)
	if err := root.Execute(); err != nil {
		var exit *exec.ExitError
		var reported server.Reported
		if errors.As(err, &reported) {
			os.Exit(1)
		}
		if errors.As(err, &exit) {
			// The remote command already printed its error.
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// project loads the config and resolves the selected environment.
func project() (*config.File, *config.Spec, error) {
	f, err := config.Load(g.config)
	if err != nil {
		return nil, nil, err
	}
	env := g.env
	if env == "" {
		if env, err = f.DefaultEnv(); err != nil {
			return nil, nil, err
		}
	}
	sp, err := f.Resolve(env)
	if err != nil {
		return nil, nil, err
	}
	if g.server != "" {
		sp.Server = g.server
	}
	return f, sp, nil
}

// target returns the server for commands that may run without a config file.
func target() (*remote.Target, *config.Spec, error) {
	if g.server != "" {
		if _, err := os.Stat(g.config); err != nil {
			t, err := remote.New(g.server)
			return t, nil, err
		}
	}
	_, sp, err := project()
	if err != nil {
		return nil, nil, err
	}
	t, err := remote.New(sp.Server)
	return t, sp, err
}

// appTarget is target() for commands that need an app and environment.
func appTarget() (*remote.Target, *config.Spec, error) {
	_, sp, err := project()
	if err != nil {
		return nil, nil, err
	}
	t, err := remote.New(sp.Server)
	return t, sp, err
}

func appArgs(sp *config.Spec) []string { return []string{"--app", sp.App, "--env", sp.Env} }

// ensureBinary makes sure the server runs the same huck as this CLI,
// uploading or downloading it if needed. It returns the server info.
func ensureBinary(t *remote.Target, binary string) (*remote.Info, error) {
	if t.Local() {
		return t.Info()
	}
	info, _ := t.Info()
	arch := ""
	if info != nil {
		arch = info.Arch
	} else {
		a, err := t.Arch()
		if err != nil {
			return nil, fmt.Errorf("connect to %s: %w", t.Dest, err)
		}
		arch = a
	}

	upload := func(path string) (*remote.Info, error) {
		sum, err := remote.FileSHA256(path)
		if err != nil {
			return nil, err
		}
		if info != nil && info.SHA256 == sum {
			return info, nil
		}
		fmt.Printf("--> installing huck on %s\n", t.Dest)
		if err := t.Upload(path, t.Bin); err != nil {
			return nil, fmt.Errorf("upload huck: %w", err)
		}
		return t.Info()
	}

	if binary != "" {
		return upload(binary)
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == arch {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		return upload(exe)
	}
	// A dev build looks for a server binary next to itself, as installed by
	// `make install`, so cross-platform deploys need no --binary flag.
	if Version == "dev" {
		if exe, err := os.Executable(); err == nil {
			if real, err := filepath.EvalSymlinks(exe); err == nil {
				exe = real
			}
			sibling := filepath.Join(filepath.Dir(exe), "huck-linux-"+arch)
			if _, err := os.Stat(sibling); err == nil {
				return upload(sibling)
			}
		}
	}
	if Version != "dev" {
		if info != nil && info.Version == Version {
			return info, nil
		}
		url := fmt.Sprintf("https://github.com/%s/releases/download/v%s/huck_linux_%s", ReleaseRepo, strings.TrimPrefix(Version, "v"), arch)
		fmt.Printf("--> installing huck %s on %s\n", Version, t.Dest)
		script := fmt.Sprintf("mkdir -p %s && curl -fsSL %s -o %s.tmp && chmod +x %s.tmp && mv %s.tmp %s",
			remote.Quote(dirOf(t.Bin)), remote.Quote(url), t.Bin, t.Bin, t.Bin, t.Bin)
		if _, err := remote.Output(t.Shell(false, script)); err != nil {
			return nil, fmt.Errorf("download huck on the server: %w", err)
		}
		return t.Info()
	}
	if info == nil {
		return nil, fmt.Errorf("this is a development build for %s/%s and the server is linux/%s.\n"+
			"Run `make install` in the huck source tree, which also installs huck-linux-%s next to huck,\n"+
			"or build one with `CGO_ENABLED=0 GOOS=linux GOARCH=%s go build -o huck-linux-%s ./cmd/huck` and pass --binary huck-linux-%s",
			runtime.GOOS, runtime.GOARCH, arch, arch, arch, arch, arch)
	}
	return info, nil
}

func dirOf(p string) string {
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "."
}

// passthrough runs a server command attached to the terminal.
func passthrough(t *remote.Target, tty bool, args ...string) error {
	return remote.Run(t.Huck(tty, args...))
}
