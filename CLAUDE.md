# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

The tool is named **huck** (Go module `github.com/gridcell/huck`), even though the directory is `simple-deploy`. It is a single Go binary that deploys Docker containers to one server over SSH, with Caddy for routing and HTTPS. `README.md` covers user-facing behaviour. `DESIGN.md` covers the design decisions and why they were made. Read `DESIGN.md` before you change architecture, transport, routing or the deploy flow.

## Commands

```sh
make test                                   # go vet ./... && go test ./...  (same as CI)
make build                                  # static ./huck (CGO_ENABLED=0)
make                                        # ./huck plus huck-linux-amd64 and huck-linux-arm64
go test ./internal/config -run TestEnvironments   # one test
```

Builds must stay `CGO_ENABLED=0`. Server binaries must run on any Linux, Alpine included, which is why SQLite uses the pure-Go `modernc.org/sqlite`. Do not add cgo dependencies. `Version` is set through ldflags on `internal/cli.Version`.

Releases: GoReleaser (`.goreleaser.yaml`) publishes plain binaries named `huck_<os>_<arch>`. `action.yml` (the GitHub Action) and the server-side self-install download these exact names, so keep them in step.

## Architecture

**One binary, two sides.** The same `huck` runs as the CLI on the laptop or CI runner and as `huck server <cmd>` on the server. The `server` subcommand tree is hidden (`internal/cli/server.go`). The CLI calls it over SSH, streams data such as image tarballs, asset archives and secrets on stdin, and relays the output. There is no daemon. All state lives on the server, so deploys from a laptop and from CI share one history.

Request flow for a typical command:

1. `internal/cli` (cobra) loads `huck.yml` with `internal/config`. `config.Load` returns a `*File`, and `File.Resolve(env)` returns a `*Spec`: the environment's settings merged over the top level, with every default filled in. The rest of the code works only with `Spec`.
2. `internal/remote` builds a `Target`. It shells out to the system `ssh` binary with ControlMaster multiplexing and `HUCK_SSH_OPTS`. `server: local` runs the same commands without SSH. Before a deploy, `cli/root.go:ensureBinary` compares the server binary's SHA-256 and uploads or installs a matching binary when it differs.
3. On the server, `internal/server` (`server.Open`) does the work. It drives the `docker` CLI through `internal/docker`, records state in SQLite through `internal/state` (tables: `deploys`, `envs`, `backups`), and takes per-environment `flock` locks.
4. Routing: `internal/caddy` builds the whole Caddy JSON config from the state DB on every change. `server.applyRoutes` writes it and runs `caddy reload` through `docker exec`. The Caddy admin API must stay on localhost inside the Caddy container.
5. `internal/ui` is the dashboard, served by `huck server ui` on 127.0.0.1 and reached through the SSH tunnel that `huck ui` opens. Dashboard actions start separate `huck server` processes so that they use the same locks as the CLI. HTML templates are in `internal/ui/templates/`.

Server-side files by concern: `deploy.go` (deploy, rollback, redeploy flow), `containers.go`, `assets.go` (seed/sync assets into volumes), `backup.go` (tar.gz backups, S3 through minio-go, cron schedules), `ops.go` (other operations).

Conventions that span packages:
- Naming: containers are `<app>-<env>-<release>`, volumes are `<app>-<env>-<name>`, Tailscale sidecars are `huck-ts-<app>-<env>`. A release ID is a UTC timestamp (`20060102150405`). The helpers are in `server/server.go`.
- `server.Reported` wraps an error that the server already printed, so the CLI does not print it a second time (see `cli/root.go`).
- Rollback and redeploy create a new release ID that reuses the old image, config and assets. They never reuse container names.

## Local testing

Set `server: local` and point `HUCK_DATA_DIR` at a scratch directory (the default is `/var/lib/huck`). Run `huck setup --skip-system --http-port 8080 --https-port 8443` and use `domain: localhost`. A dev build installs itself only on a server with the same OS and architecture. For other servers it uploads `huck-linux-<arch>` from its own directory, or the file given with `--binary`. `HUCK_REMOTE_BIN` overrides the server binary path.

Unit tests cover config resolution, Caddy config generation, asset streaming, and server helpers such as tar traversal checks, schedules and env files. Nothing tests Docker, SSH or Tailscale end to end. The Tailscale sidecar has not been tested against a real tailnet.

## Docs

User-facing docs (`README.md`, `DESIGN.md`) follow a plain, Simplified-Technical-English style: short sentences, active voice, no filler. Keep that style when you edit them, and update the README settings and commands tables when you change config keys or commands.
