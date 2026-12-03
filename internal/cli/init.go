package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/gridcell/huck/internal/config"
)

func initCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create huck.yml by answering a few questions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := os.Stat(g.config); err == nil && !force {
				return fmt.Errorf("%s already exists (use --force to overwrite)", g.config)
			}
			p := &prompter{in: bufio.NewReader(os.Stdin)}
			return runInit(p, filepath.Dir(g.config), g.config)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing huck.yml")
	return cmd
}

type prompter struct{ in *bufio.Reader }

func (p *prompter) ask(q, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", q, def)
	} else {
		fmt.Printf("%s: ", q)
	}
	line, _ := p.in.ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

func (p *prompter) yes(q string, def bool) bool {
	d := "y/N"
	if def {
		d = "Y/n"
	}
	for {
		a := strings.ToLower(p.ask(q+" ("+d+")", ""))
		switch a {
		case "":
			return def
		case "y", "yes":
			return true
		case "n", "no":
			return false
		}
	}
}

func (p *prompter) choose(q string, options []string, def string) string {
	for {
		a := p.ask(fmt.Sprintf("%s (%s)", q, strings.Join(options, "/")), def)
		for _, o := range options {
			if a == o {
				return a
			}
		}
		fmt.Printf("  please answer one of: %s\n", strings.Join(options, ", "))
	}
}

var exposeRe = regexp.MustCompile(`(?mi)^\s*EXPOSE\s+(\d+)`)

func runInit(p *prompter, dir, path string) error {
	abs, _ := filepath.Abs(dir)
	defApp := sanitizeName(filepath.Base(abs))
	fmt.Println("This creates huck.yml. Press enter to accept the value in brackets.")
	fmt.Println()

	app := sanitizeName(p.ask("App name", defApp))
	srv := p.ask("Server, as an SSH destination (e.g. deploy@203.0.113.10) or \"local\"", "")
	for srv == "" {
		srv = p.ask("Server is required", "")
	}

	access := p.choose("Who can reach the app: public internet, tailnet only, or none (workers only)", []string{"public", "tailnet", "none"}, "public")
	var domain, port string
	if access == "public" {
		domain = p.ask("Domain (prod will be served at <app>.<domain>)", "")
		for domain == "" {
			domain = p.ask("Domain is required for public apps", "")
		}
	}
	if access != "none" {
		defPort := "3000"
		if b, err := os.ReadFile(filepath.Join(dir, "Dockerfile")); err == nil {
			if m := exposeRe.FindSubmatch(b); m != nil {
				defPort = string(m[1])
			}
		}
		port = p.ask("Port your app listens on inside the container", defPort)
	}

	_, hasDockerfile := os.Stat(filepath.Join(dir, "Dockerfile"))
	defImage := "build"
	if hasDockerfile != nil {
		defImage = "registry"
	}
	imageMode := p.choose("Image: build locally from the Dockerfile, or pull from a registry that CI pushes to", []string{"build", "registry"}, defImage)
	registry := ""
	if imageMode == "registry" {
		registry = p.ask("Image name without tag", guessRegistry(dir, app))
	}

	health := ""
	if access != "none" {
		health = p.ask("Health check path (must return 2xx/3xx; \"/\" accepts anything below 500)", "/")
	}

	volume := p.ask("Persistent data: mount path inside the container (blank for none)", "")
	backup := false
	if volume != "" {
		backup = p.yes("Back up this volume daily?", true)
	}
	dev := p.yes("Add a dev environment as well as prod?", false)
	workflow := p.yes("Create a GitHub Actions workflow?", false)

	var b strings.Builder
	fmt.Fprintf(&b, "# huck config. Reference: https://github.com/%s#configuration\n", ReleaseRepo)
	fmt.Fprintf(&b, "app: %s\nserver: %s\n", app, srv)
	if domain != "" {
		fmt.Fprintf(&b, "domain: %s\n", domain)
	}
	if access == "tailnet" {
		b.WriteString("tailnet: true      # needs a TS_AUTHKEY secret; see the README\n")
	}
	if access == "none" {
		b.WriteString("route: false\n")
	} else {
		fmt.Fprintf(&b, "port: %s\n", port)
	}
	if registry != "" {
		fmt.Fprintf(&b, "\nimage:\n  registry: %s   # tag defaults to the git commit SHA\n", registry)
	}
	if health != "" && health != "/" {
		fmt.Fprintf(&b, "\nhealthcheck:\n  path: %s\n", health)
	}
	if volume != "" {
		fmt.Fprintf(&b, "\nvolumes:\n  data: %s\n", volume)
	}
	if backup {
		b.WriteString("\nbackup:\n  schedule: daily   # 03:00 server time\n  keep: 7\n")
	}
	b.WriteString("\n# env:\n#   LOG_LEVEL: info\n# secrets:          # values come from env vars or .env.<environment>\n#   - SESSION_KEY\n")
	if access == "none" {
		b.WriteString("\nworkers:\n  worker:\n    command: ./start-worker   # change this\n")
	}
	if dev {
		b.WriteString("\nenvironments:\n  prod: {}\n  dev:\n")
		if backup {
			b.WriteString("    backup: false\n")
		} else {
			b.WriteString("    # override any setting for dev here\n    resources:\n      memory: 256m\n")
		}
	}

	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return err
	}
	fmt.Printf("\nwrote %s\n", path)

	// Validate what we wrote.
	f, err := config.Load(path)
	if err != nil {
		return err
	}
	for _, env := range f.Environments() {
		sp, err := f.Resolve(env)
		if err != nil {
			return fmt.Errorf("generated config is invalid, please report this: %w", err)
		}
		switch {
		case sp.Host != "":
			fmt.Printf("  %s -> https://%s\n", env, sp.Host)
		case sp.Tailnet != nil:
			fmt.Printf("  %s -> https://%s.<your-tailnet>.ts.net\n", env, sp.Tailnet.Hostname)
		}
	}

	if err := ensureGitignore(dir); err != nil {
		return err
	}
	if workflow {
		if err := writeWorkflow(dir, app, registry, access == "tailnet"); err != nil {
			return err
		}
	}
	fmt.Println("\nNext steps:")
	fmt.Println("  huck setup      prepare the server (once per server)")
	fmt.Println("  huck deploy     deploy prod")
	if dev {
		fmt.Println("  huck deploy -e dev")
	}
	return nil
}

func sanitizeName(s string) string {
	s = strings.ToLower(s)
	s = regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

func guessRegistry(dir, app string) string {
	remote := git(dir, "remote", "get-url", "origin")
	m := regexp.MustCompile(`github\.com[:/]([^/]+)/`).FindStringSubmatch(remote)
	if m != nil {
		return "ghcr.io/" + strings.ToLower(m[1]) + "/" + app
	}
	return "ghcr.io/OWNER/" + app
}

func ensureGitignore(dir string) error {
	path := filepath.Join(dir, ".gitignore")
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), ".env.*") {
		return nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if len(b) > 0 && !strings.HasSuffix(string(b), "\n") {
		f.WriteString("\n")
	}
	_, err = f.WriteString("# huck secrets\n.env.*\n")
	fmt.Println("added .env.* to .gitignore")
	return err
}

func writeWorkflow(dir, app, registry string, tailnet bool) error {
	wdir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wdir, 0o755); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(`name: Deploy

on:
  push:
    branches: [main]
  workflow_dispatch:

concurrency:
  group: deploy-prod
  cancel-in-progress: false

jobs:
  deploy:
    runs-on: ubuntu-latest
`)
	if registry != "" {
		b.WriteString("    permissions:\n      contents: read\n      packages: write\n")
	}
	b.WriteString("    steps:\n      - uses: actions/checkout@v4\n")
	if registry != "" {
		fmt.Fprintf(&b, `      - uses: docker/login-action@v3
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}
      # QEMU and Buildx build the image for both server architectures.
      # Keep only your server's platform for a faster build.
      - uses: docker/setup-qemu-action@v3
      - uses: docker/setup-buildx-action@v3
      - uses: docker/build-push-action@v6
        with:
          push: true
          platforms: linux/amd64,linux/arm64
          tags: %s:${{ github.sha }}
`, registry)
	}
	fmt.Fprintf(&b, `      - uses: %s@v1
        with:
          env: prod
          ssh-key: ${{ secrets.HUCK_SSH_KEY }}
          known-hosts: ${{ secrets.HUCK_KNOWN_HOSTS }}
`, ReleaseRepo)
	b.WriteString("        env:\n          # Pass each secret listed in huck.yml, for example:\n          # SESSION_KEY: ${{ secrets.SESSION_KEY }}\n")
	if tailnet {
		b.WriteString("          TS_AUTHKEY: ${{ secrets.TS_AUTHKEY }}\n")
	}
	path := filepath.Join(wdir, "deploy.yml")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", path)
	fmt.Println("  add repository secrets HUCK_SSH_KEY (private key) and HUCK_KNOWN_HOSTS (output of `ssh-keyscan <server>`)")
	return nil
}
