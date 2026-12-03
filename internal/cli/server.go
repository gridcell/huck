package cli

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/gridcell/huck/internal/docker"
	"github.com/gridcell/huck/internal/remote"
	"github.com/gridcell/huck/internal/server"
	"github.com/gridcell/huck/internal/ui"
)

// serverCmd holds the commands the CLI runs on the server over SSH.
func serverCmd() *cobra.Command {
	root := &cobra.Command{
		Use:    "server",
		Short:  "Commands that run on the server (used by huck over SSH)",
		Hidden: true,
	}
	var app, env string
	appFlags := func(c *cobra.Command, required bool) *cobra.Command {
		c.Flags().StringVar(&app, "app", "", "app name")
		c.Flags().StringVar(&env, "env", "", "environment")
		if required {
			c.MarkFlagRequired("app")
			c.MarkFlagRequired("env")
		}
		return c
	}
	// with opens the server state for the duration of fn.
	with := func(fn func(ctx context.Context, s *server.Server) error) error {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer cancel()
		s, err := server.Open(os.Stdout)
		if err != nil {
			return err
		}
		defer s.Close()
		return fn(ctx, s)
	}

	var asJSON bool
	version := &cobra.Command{
		Use: "version",
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, _ := os.Executable()
			sum, _ := remote.FileSHA256(exe)
			info := remote.Info{Version: Version, OS: runtime.GOOS, Arch: runtime.GOARCH, SHA256: sum, DataDir: server.DataDir()}
			if asJSON {
				return json.NewEncoder(os.Stdout).Encode(info)
			}
			fmt.Printf("huck %s (%s/%s)\n", info.Version, info.OS, info.Arch)
			return nil
		},
	}
	version.Flags().BoolVar(&asJSON, "json", false, "JSON output")

	var httpPort, httpsPort int
	initC := &cobra.Command{
		Use: "init",
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := server.DataDir()
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			return with(func(ctx context.Context, s *server.Server) error {
				if err := s.Init(ctx, server.Settings{HTTPPort: httpPort, HTTPSPort: httpsPort}); err != nil {
					return err
				}
				fmt.Println("server ready: network, Caddy and data directory are set up")
				return nil
			})
		},
	}
	initC.Flags().IntVar(&httpPort, "http-port", 0, "host port for HTTP (default 80)")
	initC.Flags().IntVar(&httpsPort, "https-port", 0, "host port for HTTPS (default 443)")

	deploy := &cobra.Command{
		Use: "deploy",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error { return s.DeployFromStream(ctx, os.Stdin) })
		},
	}

	var id, ref string
	imageTag := &cobra.Command{
		Use: "image-tag",
		RunE: func(cmd *cobra.Command, args []string) error {
			d := &docker.Client{}
			ctx := context.Background()
			if d.ImageID(ctx, id) != id {
				return fmt.Errorf("image %s not present", id)
			}
			_, err := d.Output(ctx, "tag", id, ref)
			return err
		},
	}
	imageTag.Flags().StringVar(&id, "id", "", "image id")
	imageTag.Flags().StringVar(&ref, "ref", "", "tag to apply")

	imageLoad := &cobra.Command{
		Use: "image-load",
		RunE: func(cmd *cobra.Command, args []string) error {
			zr, err := gzip.NewReader(os.Stdin)
			if err != nil {
				return err
			}
			d := &docker.Client{Log: os.Stdout}
			return d.RunIn(context.Background(), zr, "load", "-q")
		},
	}

	var release, actorName string
	rollback := appFlags(&cobra.Command{
		Use: "rollback",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				return s.Rollback(ctx, app, env, release, actorName)
			})
		},
	}, true)
	rollback.Flags().StringVar(&release, "release", "", "release to roll back to (default: the previous one)")
	rollback.Flags().StringVar(&actorName, "actor", "", "who started it")

	redeploy := appFlags(&cobra.Command{
		Use: "redeploy",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error { return s.Redeploy(ctx, app, env, actorName) })
		},
	}, true)
	redeploy.Flags().StringVar(&actorName, "actor", "", "who started it")

	status := appFlags(&cobra.Command{
		Use: "status",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				list, err := s.Status(ctx, app)
				if err != nil {
					return err
				}
				if asJSON {
					return json.NewEncoder(os.Stdout).Encode(list)
				}
				printStatus(list, env)
				return nil
			})
		},
	}, false)
	status.Flags().BoolVar(&asJSON, "json", false, "JSON output")

	var limit int
	history := appFlags(&cobra.Command{
		Use: "history",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				list, err := s.Store.History(app, env, limit)
				if err != nil {
					return err
				}
				if len(list) == 0 {
					fmt.Println("no deploys yet")
					return nil
				}
				tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "ID\tAPP\tENV\tRELEASE\tKIND\tSTATUS\tSTARTED\tTOOK\tBY\tCOMMIT\tMESSAGE")
				for _, d := range list {
					sha := d.GitSHA
					if len(sha) > 7 {
						sha = sha[:7]
					}
					fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.App, d.Env, d.Release, d.Kind, d.Status,
						ago(d.StartedAt), d.Duration(), d.Actor, sha, truncate(d.Message, 50))
				}
				return tw.Flush()
			})
		},
	}, false)
	history.Flags().IntVarP(&limit, "limit", "n", 20, "number of deploys")

	deployLog := appFlags(&cobra.Command{
		Use: "deploy-log [id]",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				var logPath string
				if len(args) == 1 {
					n, err := strconv.ParseInt(args[0], 10, 64)
					if err != nil {
						return fmt.Errorf("bad deploy id %q", args[0])
					}
					d, err := s.Store.GetDeploy(n)
					if err != nil {
						return err
					}
					logPath = d.LogPath
				} else {
					list, err := s.Store.History(app, env, 1)
					if err != nil {
						return err
					}
					if len(list) == 0 {
						return fmt.Errorf("no deploys yet")
					}
					logPath = list[0].LogPath
				}
				b, err := os.ReadFile(logPath)
				if err != nil {
					return fmt.Errorf("deploy log not found: %w", err)
				}
				os.Stdout.Write(b)
				return nil
			})
		},
	}, false)

	var worker, since string
	var follow bool
	var tail int
	logs := appFlags(&cobra.Command{
		Use: "logs",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				a, err := s.LogsArgs(ctx, app, env, worker, follow, tail, since)
				if err != nil {
					return err
				}
				return server.ExecDocker(a)
			})
		},
	}, true)
	logs.Flags().StringVar(&worker, "worker", "", "show a worker's logs")
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "follow")
	logs.Flags().IntVarP(&tail, "tail", "n", 200, "lines")
	logs.Flags().StringVar(&since, "since", "", "since (e.g. 10m)")

	execC := appFlags(&cobra.Command{
		Use: "exec -- cmd",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				a, err := s.ExecArgs(ctx, app, env, worker, args)
				if err != nil {
					return err
				}
				return server.ExecDocker(a)
			})
		},
	}, true)
	execC.Flags().StringVar(&worker, "worker", "", "run in a worker container")

	runC := appFlags(&cobra.Command{
		Use: "run -- cmd",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				a, err := s.RunArgs(ctx, app, env, args)
				if err != nil {
					return err
				}
				return server.ExecDocker(a)
			})
		},
	}, true)

	restart := appFlags(&cobra.Command{
		Use: "restart",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error { return s.Restart(ctx, app, env) })
		},
	}, true)

	secretsSet := appFlags(&cobra.Command{
		Use: "secrets-set",
		RunE: func(cmd *cobra.Command, args []string) error {
			var values map[string]string
			if err := json.NewDecoder(os.Stdin).Decode(&values); err != nil {
				return fmt.Errorf("read secrets: %w", err)
			}
			return with(func(ctx context.Context, s *server.Server) error { return s.SecretsSet(app, env, values) })
		},
	}, true)
	secretsList := appFlags(&cobra.Command{
		Use: "secrets-list",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				names, err := s.SecretNames(app, env)
				if err != nil {
					return err
				}
				for _, n := range names {
					fmt.Println(n)
				}
				return nil
			})
		},
	}, true)
	secretsUnset := appFlags(&cobra.Command{
		Use: "secrets-unset NAME...",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error { return s.SecretsUnset(app, env, args) })
		},
	}, true)

	var volumes []string
	backupCreate := appFlags(&cobra.Command{
		Use: "backup-create",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				return s.BackupCreate(ctx, app, env, volumes, "manual")
			})
		},
	}, true)
	backupCreate.Flags().StringSliceVar(&volumes, "volume", nil, "volume(s) to back up (default: all configured)")

	backupList := appFlags(&cobra.Command{
		Use: "backup-list",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				list, err := s.Store.Backups(app, env, "", "")
				if err != nil {
					return err
				}
				if len(list) == 0 {
					fmt.Println("no backups yet")
					return nil
				}
				tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "ID\tVOLUME\tREASON\tCREATED\tSIZE\tS3\tFILE")
				for _, b := range list {
					remoteMark := ""
					if b.Remote != "" {
						remoteMark = "yes"
					}
					fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", b.ID, b.Volume, b.Reason, ago(b.CreatedAt), size(b.Size), remoteMark, b.File)
				}
				return tw.Flush()
			})
		},
	}, true)

	backupRestore := appFlags(&cobra.Command{
		Use:  "backup-restore ID",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("bad backup id %q", args[0])
			}
			return with(func(ctx context.Context, s *server.Server) error { return s.BackupRestore(ctx, app, env, n) })
		},
	}, true)

	backupDue := &cobra.Command{
		Use: "backup-due",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error { return s.BackupDue(ctx) })
		},
	}

	var withVolumes bool
	destroy := appFlags(&cobra.Command{
		Use: "destroy",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error { return s.Destroy(ctx, app, env, withVolumes) })
		},
	}, true)
	destroy.Flags().BoolVar(&withVolumes, "volumes", false, "also delete volumes and secrets")

	prune := &cobra.Command{
		Use: "prune",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error { return s.Prune(ctx) })
		},
	}

	var listen string
	uiC := &cobra.Command{
		Use: "ui",
		RunE: func(cmd *cobra.Command, args []string) error {
			return with(func(ctx context.Context, s *server.Server) error {
				return ui.Serve(ctx, s, listen, os.Stdin)
			})
		},
	}
	uiC.Flags().StringVar(&listen, "listen", "127.0.0.1:0", "address to listen on")

	root.AddCommand(version, initC, deploy, imageTag, imageLoad, rollback, redeploy, status, history, deployLog,
		logs, execC, runC, restart, secretsSet, secretsList, secretsUnset,
		backupCreate, backupList, backupRestore, backupDue, destroy, prune, uiC)
	return root
}

func printStatus(list []server.EnvStatus, onlyEnv string) {
	if len(list) == 0 {
		fmt.Println("nothing deployed yet")
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "APP\tENV\tHEALTH\tRELEASE\tADDRESS\tCONTAINERS\tDEPLOYED")
	for _, st := range list {
		if onlyEnv != "" && st.Env != onlyEnv {
			continue
		}
		addr := st.URL
		if st.Tailnet != "" {
			if addr != "" {
				addr += ", "
			}
			addr += "tailnet:" + st.Tailnet
		}
		if addr == "" {
			addr = "-"
		}
		var cs []string
		for _, c := range st.Containers {
			label := c.Role
			if c.Worker != "" {
				label = "worker:" + c.Worker
			}
			s := label + " " + c.State
			if c.Restarts > 0 {
				s += fmt.Sprintf(" (%d restarts)", c.Restarts)
			}
			cs = append(cs, s)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", st.App, st.Env, st.Health, st.Release, addr, strings.Join(cs, ", "), ago(st.UpdatedAt))
	}
	tw.Flush()
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("2006-01-02")
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
