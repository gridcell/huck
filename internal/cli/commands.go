package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/gridcell/huck/internal/remote"
	"github.com/gridcell/huck/internal/server"
)

func setupCmd() *cobra.Command {
	var binary string
	var httpPort, httpsPort int
	var skipSystem bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Prepare a server: Docker, Caddy, data directory and backup timer",
		Long: `Prepare the server for huck. Safe to run again.

- installs Docker if it is missing (using get.docker.com)
- adds the SSH user to the docker group
- creates /var/lib/huck and installs the huck binary there
- starts Caddy on ports 80 and 443
- installs a systemd timer that runs scheduled backups every 15 minutes

Uses sudo for the system steps; you may be asked for your password.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, _, err := target()
			if err != nil {
				return err
			}
			if !skipSystem {
				fmt.Printf("--> preparing %s\n", t.Dest)
				if err := remote.Run(t.Shell(!t.Local() && server.IsTTY(), setupScript(server.DefaultDataDir, remote.DefaultBin))); err != nil {
					return fmt.Errorf("server setup failed: %w", err)
				}
				// Group membership changes only apply to new SSH sessions.
				t.CloseMaster()
			}
			if t.Local() && !skipSystem {
				exe, _ := os.Executable()
				if err := t.Upload(exe, remote.DefaultBin); err != nil {
					return err
				}
			}
			if _, err := ensureBinary(t, binary); err != nil {
				return err
			}
			a := []string{"init"}
			if httpPort != 0 {
				a = append(a, "--http-port", fmt.Sprint(httpPort))
			}
			if httpsPort != 0 {
				a = append(a, "--https-port", fmt.Sprint(httpsPort))
			}
			if err := passthrough(t, false, a...); err != nil {
				return err
			}
			fmt.Println("\nNext: point DNS for your app hosts at this server, then run `huck deploy`.")
			return nil
		},
	}
	cmd.Flags().StringVar(&binary, "binary", "", "huck binary to install on the server (for cross-platform dev builds)")
	cmd.Flags().IntVar(&httpPort, "http-port", 0, "host port for HTTP (default 80)")
	cmd.Flags().IntVar(&httpsPort, "https-port", 0, "host port for HTTPS (default 443)")
	cmd.Flags().BoolVar(&skipSystem, "skip-system", false, "skip Docker install, sudo steps and the backup timer")
	return cmd
}

func setupScript(dataDir, bin string) string {
	return fmt.Sprintf(`set -e
DIR=%[1]s
BIN=%[2]s
if [ "$(id -u)" = 0 ]; then SUDO=; else SUDO=sudo; fi
if ! command -v docker >/dev/null 2>&1; then
  echo "--> installing Docker"
  curl -fsSL https://get.docker.com | $SUDO sh
fi
if [ "$(id -u)" != 0 ] && ! id -nG | grep -qw docker; then
  echo "--> adding $(id -un) to the docker group"
  $SUDO usermod -aG docker "$(id -un)"
fi
if [ ! -d "$DIR" ] || [ ! -w "$DIR" ]; then
  echo "--> creating $DIR"
  $SUDO mkdir -p "$DIR"
  $SUDO chown "$(id -u):$(id -g)" "$DIR"
fi
if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  echo "--> installing backup timer"
  $SUDO tee /etc/systemd/system/huck-backup.service >/dev/null <<EOF
[Unit]
Description=huck scheduled backups
After=docker.service

[Service]
Type=oneshot
User=$(id -un)
ExecStart=$BIN server backup-due
EOF
  $SUDO tee /etc/systemd/system/huck-backup.timer >/dev/null <<EOF
[Unit]
Description=Run huck scheduled backups every 15 minutes

[Timer]
OnCalendar=*:0/15
Persistent=true

[Install]
WantedBy=timers.target
EOF
  $SUDO systemctl daemon-reload
  $SUDO systemctl enable --now huck-backup.timer >/dev/null
else
  echo "warning: systemd not found; scheduled backups will not run"
fi
`, remote.Quote(dataDir), remote.Quote(bin))
}

func rollbackCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rollback [release]",
		Short: "Redeploy the previous release, or a given one",
		Long:  "Redeploy an earlier release with its image, config and assets. Hooks are not run.\nSee releases with `huck history`.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f, sp, err := project()
			if err != nil {
				return err
			}
			t, err := remote.New(sp.Server)
			if err != nil {
				return err
			}
			a := append([]string{"rollback"}, appArgs(sp)...)
			if len(args) == 1 {
				a = append(a, "--release", args[0])
			}
			return passthrough(t, false, append(a, "--actor", actor(f.Dir))...)
		},
	}
}

func redeployCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "redeploy",
		Short: "Recreate the live containers without changes (applies new secrets)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f, sp, err := project()
			if err != nil {
				return err
			}
			t, err := remote.New(sp.Server)
			if err != nil {
				return err
			}
			return passthrough(t, false, append(append([]string{"redeploy"}, appArgs(sp)...), "--actor", actor(f.Dir))...)
		},
	}
}

func statusCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show deployed apps, health and current releases",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := target()
			if err != nil {
				return err
			}
			a := []string{"status"}
			if sp != nil && !all {
				a = append(a, "--app", sp.App)
			}
			return passthrough(t, false, a...)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "show every app on the server")
	return cmd
}

func historyCmd() *cobra.Command {
	var all bool
	var limit int
	cmd := &cobra.Command{
		Use:   "history",
		Short: "Show past deploys",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := target()
			if err != nil {
				return err
			}
			a := []string{"history", "-n", fmt.Sprint(limit)}
			if sp != nil && !all {
				a = append(a, appArgs(sp)...)
			}
			return passthrough(t, false, a...)
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "show every app on the server")
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "number of deploys")
	return cmd
}

func logsCmd() *cobra.Command {
	var follow bool
	var tail int
	var worker, since, deployID string
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Show app logs, or the log of a deploy",
		Example: `  huck logs -f              follow the web container's logs
  huck logs --worker jobs   show a worker's logs
  huck logs --deploy        show the latest deploy's log
  huck logs --deploy=42     show the log of deploy 42 (ids are in huck history)`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			if deployID != "" {
				a := append([]string{"deploy-log"}, appArgs(sp)...)
				if deployID != "latest" {
					a = append(a, deployID)
				}
				return passthrough(t, false, a...)
			}
			a := append([]string{"logs", "-n", fmt.Sprint(tail)}, appArgs(sp)...)
			if follow {
				a = append(a, "-f")
			}
			if worker != "" {
				a = append(a, "--worker", worker)
			}
			if since != "" {
				a = append(a, "--since", since)
			}
			return passthrough(t, false, a...)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow new output")
	cmd.Flags().IntVarP(&tail, "tail", "n", 200, "number of lines")
	cmd.Flags().StringVar(&worker, "worker", "", "show a worker's logs")
	cmd.Flags().StringVar(&since, "since", "", "only logs newer than this (e.g. 10m, 2h)")
	cmd.Flags().StringVar(&deployID, "deploy", "", "show a deploy log (default: latest)")
	cmd.Flags().Lookup("deploy").NoOptDefVal = "latest"
	return cmd
}

func execCmd() *cobra.Command {
	var worker string
	cmd := &cobra.Command{
		Use:   "exec [-- command]",
		Short: "Run a command in the live container (default: sh)",
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			if len(args) == 0 {
				args = []string{"sh"}
			}
			a := append([]string{"exec"}, appArgs(sp)...)
			if worker != "" {
				a = append(a, "--worker", worker)
			}
			return passthrough(t, server.IsTTY(), append(append(a, "--"), args...)...)
		},
	}
	cmd.Flags().StringVar(&worker, "worker", "", "run in a worker container")
	return cmd
}

func runCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run -- command",
		Short: "Run a one-off container with the app's image, env and volumes",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			a := append(append([]string{"run"}, appArgs(sp)...), "--")
			return passthrough(t, server.IsTTY(), append(a, args...)...)
		},
	}
}

func restartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "restart",
		Short: "Restart the live containers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			return passthrough(t, false, append([]string{"restart"}, appArgs(sp)...)...)
		},
	}
}

func secretsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Manage secrets stored on the server",
		Long: `Secrets are stored on the server per environment, in a file only the huck user can read.
deploy also uploads secrets it finds in environment variables or .env.<environment>.
Changes apply on the next deploy; run ` + "`huck redeploy`" + ` to apply them now.`,
	}
	set := &cobra.Command{
		Use:   "set NAME=value... | NAME...",
		Short: "Set secrets. A bare NAME reads the value from the environment or prompts for it",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			values := map[string]string{}
			in := bufio.NewReader(os.Stdin)
			for _, a := range args {
				k, v, ok := strings.Cut(a, "=")
				if !ok {
					if ev, found := os.LookupEnv(k); found {
						v = ev
					} else {
						fmt.Fprintf(os.Stderr, "%s: ", k)
						line, _ := in.ReadString('\n')
						v = strings.TrimRight(line, "\r\n")
					}
				}
				values[k] = v
			}
			b, _ := json.Marshal(values)
			c := t.Huck(false, append([]string{"secrets-set"}, appArgs(sp)...)...)
			c.Stdin = strings.NewReader(string(b))
			c.Stdout, c.Stderr = os.Stdout, os.Stderr
			if err := c.Run(); err != nil {
				return err
			}
			fmt.Printf("saved %d secret(s) for %s-%s. Run `huck redeploy -e %s` to apply them now.\n", len(values), sp.App, sp.Env, sp.Env)
			return nil
		},
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List secret names (values are not shown)",
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			return passthrough(t, false, append([]string{"secrets-list"}, appArgs(sp)...)...)
		},
	}
	unset := &cobra.Command{
		Use:   "unset NAME...",
		Short: "Remove secrets",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			return passthrough(t, false, append(append([]string{"secrets-unset"}, appArgs(sp)...), args...)...)
		},
	}
	cmd.AddCommand(set, list, unset)
	return cmd
}

func backupCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "backup", Short: "Back up and restore volumes"}
	var volumes []string
	create := &cobra.Command{
		Use:   "create",
		Short: "Back up volumes now",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			a := append([]string{"backup-create"}, appArgs(sp)...)
			for _, v := range volumes {
				a = append(a, "--volume", v)
			}
			return passthrough(t, false, a...)
		},
	}
	create.Flags().StringSliceVar(&volumes, "volume", nil, "volume to back up (default: all in backup.volumes)")
	list := &cobra.Command{
		Use:   "list",
		Short: "List backups",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			return passthrough(t, false, append([]string{"backup-list"}, appArgs(sp)...)...)
		},
	}
	var yes bool
	restore := &cobra.Command{
		Use:   "restore ID",
		Short: "Replace a volume's data with a backup (takes a backup of the current data first)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			if !yes && !confirm(fmt.Sprintf("Restore backup %s into %s-%s? The app is stopped during the restore.", args[0], sp.App, sp.Env)) {
				return fmt.Errorf("cancelled")
			}
			return passthrough(t, false, append(append([]string{"backup-restore"}, appArgs(sp)...), args[0])...)
		},
	}
	restore.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	cmd.AddCommand(create, list, restore)
	return cmd
}

func destroyCmd() *cobra.Command {
	var volumes, yes bool
	cmd := &cobra.Command{
		Use:   "destroy",
		Short: "Remove an environment's containers and routes",
		Long:  "Remove an environment's containers, routes and images. Volumes and secrets are kept unless --volumes is given. Backups are always kept.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, sp, err := appTarget()
			if err != nil {
				return err
			}
			if !yes {
				what := "containers and routes"
				if volumes {
					what = "containers, routes, VOLUMES (all data) and secrets"
				}
				fmt.Printf("This removes the %s of %s-%s on %s.\nType %s-%s to confirm: ", what, sp.App, sp.Env, sp.Server, sp.App, sp.Env)
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				if strings.TrimSpace(line) != sp.App+"-"+sp.Env {
					return fmt.Errorf("cancelled")
				}
			}
			a := append([]string{"destroy"}, appArgs(sp)...)
			if volumes {
				a = append(a, "--volumes")
			}
			return passthrough(t, false, a...)
		},
	}
	cmd.Flags().BoolVar(&volumes, "volumes", false, "also delete volumes and secrets")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")
	return cmd
}

func pruneCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "prune",
		Short: "Remove old images, releases and history on the server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, _, err := target()
			if err != nil {
				return err
			}
			return passthrough(t, false, "prune")
		},
	}
}

func configCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "config",
		Short: "Print the resolved config of an environment, with defaults filled in",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, sp, err := project()
			if err != nil {
				return err
			}
			fmt.Printf("# environment: %s\n", sp.Env)
			enc := yaml.NewEncoder(os.Stdout)
			enc.SetIndent(2)
			return enc.Encode(sp)
		},
	}
}

func confirm(q string) bool {
	fmt.Printf("%s [y/N] ", q)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}
