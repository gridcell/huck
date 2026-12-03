# huck

huck deploys Docker containers to your own server. It runs many apps, and several environments of each app, on one machine. Caddy routes traffic to them and gets HTTPS certificates. You describe each app in a short `huck.yml` file.

- Deploys with no downtime: the new container must pass a health check before it gets traffic.
- Supports persistent volumes, with files you can upload into them on deploy.
- Backs up volumes on a schedule, to the server and optionally to S3.
- Keeps a history of every deploy, with its log, and rolls back in one command.
- Supports apps that are reachable only on your Tailscale network.
- Has a web dashboard for status, logs, deploys and backups.
- Works from your laptop or from GitHub Actions.

huck has no agent or daemon on the server. The CLI connects over SSH and runs a copy of itself on the server.

## Requirements

- A Linux server (amd64 or arm64) that you can reach with SSH. The SSH user needs `sudo` for `huck setup`.
- Docker on the machine you deploy from, if huck builds your image. Docker on the server is installed by `huck setup`.
- If huck builds your image and the server has a different architecture from your machine, for example an arm64 server and an amd64 laptop, Docker needs QEMU emulation. Docker Desktop includes it. On Linux, run `docker run --privileged --rm tonistiigi/binfmt --install all` once after each reboot, or install your distribution's `qemu-user-static` package.
- DNS records that point your app hostnames at the server, for public apps.

## Install

Download a binary from the [releases page](https://github.com/gridcell/huck/releases). A release build downloads the matching server binary onto your server by itself.

To build from source, clone the repository and run:

```sh
make
sudo make install
```

This installs `huck` and the Linux server binaries `huck-linux-amd64` and `huck-linux-arm64` into `/usr/local/bin`. A source build uploads the server binary that matches your server. Set `PREFIX` to install somewhere else, for example `make install PREFIX=~/.local`.

## Deploy your first app

Your project needs a `Dockerfile`. The app must listen on a port inside the container.

1. Create the config. huck asks a few questions and writes `huck.yml`:

   ```sh
   huck init
   ```

2. Prepare the server. Do this once per server:

   ```sh
   huck setup
   ```

3. Deploy:

   ```sh
   huck deploy
   ```

4. Check that the app is up:

   ```sh
   huck status
   ```

To deploy another environment, add `-e`, for example `huck deploy -e dev`.

## Configuration

`huck.yml` sits next to your `Dockerfile`. This minimal file is a complete config:

```yaml
app: blog
server: deploy@203.0.113.10
domain: example.com
port: 8080
```

With it, huck:

- builds the image from `./Dockerfile` on your machine and sends it to the server over SSH
- serves the `prod` environment at `https://blog.example.com`
- checks `GET /` on port 8080 before it sends traffic to a new container
- restarts a crashed container up to 5 times

To see the full config of an environment with every default filled in, run `huck config -e <env>`.

### Write the config with an AI assistant

The [`skills/huck-config`](skills/huck-config/SKILL.md) skill teaches an AI coding assistant to write `huck.yml` for your project. The assistant reads your Dockerfile, docker-compose files, `.env` files and settings code. It then finds the port, health check, secrets, volumes, workers and migrations, and checks the result with `huck config`. The skill also helps fix configs after a failed deploy.

To use it with Claude Code, copy or link the directory into your skills directory:

```sh
ln -s "$PWD/skills/huck-config" ~/.claude/skills/huck-config
```

Then ask, for example, "set up huck.yml for this project".

### Full example

```yaml
app: blog
server: deploy@203.0.113.10
domain: example.com
port: 8080

image:
  registry: ghcr.io/me/blog        # pull this image; omit to build locally

healthcheck:
  path: /up
  timeout: 30s

restart:
  attempts: 5                      # 0 restarts the container forever

resources:
  memory: 512m
  cpus: "1"

volumes:
  data: /app/data

assets:
  - src: seed/app.db               # copied once, if missing
  - src: config/
    dest: config/
    mode: sync                     # copied on every deploy

env:
  LOG_LEVEL: info
secrets:
  - SESSION_KEY

hooks:
  pre_deploy: ./bin/migrate

workers:
  jobs:
    command: ./bin/worker

backup:
  schedule: daily
  keep: 7
  before: sqlite3 /app/data/app.db ".backup /app/data/app.db.bak"

environments:
  prod: {}
  dev:
    basic_auth:
      user: team
      password_secret: DEV_PASSWORD
    resources:
      memory: 256m
    backup: false
```

### Environments

Each key under `environments` is an environment. Its settings override the top-level settings. Maps merge, and other values replace. Set `backup: false`, `tailnet: false` or `basic_auth: false` to turn a feature off for one environment.

If there is no `environments` key, the only environment is `prod`. Commands use `prod` unless you pass `-e`. If `prod` does not exist and there is one environment, they use that one.

Hostnames follow from `app` and `domain`:

| Environment | Default host |
|---|---|
| `prod` | `<app>.<domain>` |
| any other | `<env>.<app>.<domain>` |

Set `host` to use a different hostname.

### Settings

| Key | Default | Description |
|---|---|---|
| `app` | required | App name. Lowercase letters, digits and dashes. |
| `server` | required | SSH destination, for example `deploy@203.0.113.10` or a host from `~/.ssh/config`. Use `local` to run on this machine. |
| `domain` | | Base domain for default hostnames. |
| `host` | from `domain` | Public hostname. |
| `port` | required | Port the app listens on inside the container. |
| `route` | `true` | Set `false` for apps that take no web traffic. |
| `tailnet` | | Serve on your Tailscale network only. See [Apps on a tailnet](#apps-on-a-tailnet). |
| `basic_auth` | | `user` and `password_secret`. Caddy asks for this login before it forwards a request. |
| `image.build` | `.` | Build context, relative to `huck.yml`. |
| `image.dockerfile` | `Dockerfile` | Dockerfile, relative to the build context. |
| `image.registry` | | Image name without tag. If set, the server pulls `<registry>:<tag>` and huck does not build. |
| `image.username`, `image.password_secret` | | Login for a private registry. |
| `command` | image default | Command for the main container. A string runs with `sh -c`. A list runs as is. |
| `healthcheck.path` | `/` | Path checked before a new container gets traffic. A custom path must return 2xx or 3xx. The default `/` accepts any status below 500. |
| `healthcheck.timeout` | `30s` | How long the new container has to become healthy. |
| `restart.attempts` | `5` | Docker restart policy `on-failure:N`. `0` means `unless-stopped`. |
| `resources.memory`, `resources.cpus` | none | Docker memory and CPU limits. |
| `strategy` | `rolling` | `rolling` runs the old and new containers side by side for a short time. `recreate` stops the old container first, which gives a few seconds of downtime. |
| `drain` | `10s` | How long the old container keeps running after traffic moves, so open requests can finish. |
| `stop_timeout` | `10s` | Time a container has to exit after `SIGTERM`. |
| `keep_releases` | `5` | Releases kept on the server for rollback. |
| `volumes` | | Map of volume name to mount path. |
| `assets` | | Files copied into volumes on deploy. See [Persistent data and assets](#persistent-data-and-assets). |
| `env` | | Environment variables. |
| `secrets` | | Names of secret environment variables. See [Secrets](#secrets). |
| `hooks.pre_deploy` | | Command run once in a one-off container before traffic moves. If it fails, the deploy stops. |
| `workers` | | Extra containers from the same image, each with its own `command`. They get no traffic. |
| `backup` | | See [Backups](#backups). |

Every container gets `HUCK_APP`, `HUCK_ENV` and `HUCK_RELEASE` as environment variables. Containers of an app can reach each other at `<app>-<env>` on the shared Docker network.

## Secrets

List secret names in `huck.yml`. Never put values there.

```yaml
secrets:
  - SESSION_KEY
  - DATABASE_URL
```

On deploy, huck reads each value from an environment variable with the same name. If there is none, it reads `.env.<environment>` next to `huck.yml`. `huck init` adds `.env.*` to `.gitignore`.

huck stores the values on the server, in a file that only the deploy user can read. A deploy keeps values already on the server, so you do not need the `.env` file on every machine you deploy from. If a secret has no value anywhere, the deploy stops before it changes anything.

To manage secrets without a deploy:

```sh
huck secrets set SESSION_KEY=abc123
huck secrets set DATABASE_URL      # reads the value from your environment, or asks for it
huck secrets list
huck secrets unset OLD_KEY
huck redeploy                      # restart the containers with the new values
```

## Persistent data and assets

A volume keeps its data across deploys. huck names it `<app>-<env>-<name>`:

```yaml
volumes:
  data: /app/data
```

When huck creates a volume, it first copies in the files and ownership that the image has at the mount path. If your image runs as a non-root user that owns `/app/data`, the app can write to the volume.

Assets are files from your project that huck copies into a volume on deploy, for example a starter SQLite database or config files:

```yaml
assets:
  - src: seed/app.db         # file -> /app/data/app.db
  - src: seed/app.db
    dest: db/main.db         # file -> /app/data/db/main.db
  - src: config/
    dest: config/            # directory -> /app/data/config/
    mode: sync
```

| Mode | What it does |
|---|---|
| `seed` (default) | Copies a file only if it does not exist in the volume. A deploy never overwrites your live data. |
| `sync` | Copies files on every deploy. huck first archives the files it overwrites into the backups directory. |

`volume` defaults to the only volume, if there is one. New files get the owner of the volume root. Set `owner: "1000:1000"` on an asset to choose a different owner.

A rollback copies the `sync` assets of the release you roll back to.

## Backups

```yaml
backup:
  volumes: [data]          # default: all volumes
  schedule: daily          # hourly, daily (03:00), weekly (Sunday 03:00), or a cron expression
  keep: 7
  before: sqlite3 /app/data/app.db ".backup /app/data/app.db.bak"
  consistency: none        # or stop: stop the app during the backup
  s3:
    bucket: my-backups
    endpoint: s3.amazonaws.com
```

huck archives each volume to `/var/lib/huck/backups/<app>/<env>/` on the server. `huck setup` installs a systemd timer that checks every 15 minutes for backups that are due.

A file copy of a database that is being written can be broken. Use `before` to make a consistent copy inside the app container first, or set `consistency: stop`.

With `s3`, huck also uploads each backup to S3 or any S3-compatible service, such as Cloudflare R2, Backblaze B2 or MinIO. Put the credentials in the secrets `S3_ACCESS_KEY_ID` and `S3_SECRET_ACCESS_KEY`, or name other secrets with `access_key_secret` and `secret_key_secret`. If the upload fails, huck keeps the local copy.

```sh
huck backup create          # back up now
huck backup list
huck backup restore 42      # replace the volume's data with backup 42
```

A restore first backs up the current data. Then it stops the app, replaces the volume contents, and starts the app again. If the local file is gone, huck downloads it from S3.

## Apps on a tailnet

An app with `tailnet: true` is reachable only on your [Tailscale](https://tailscale.com) network, at `https://<hostname>.<your-tailnet>.ts.net`. It is not reachable from the internet, even if the server is.

```yaml
app: wiki
server: deploy@203.0.113.10
port: 3000
tailnet: true                # hostname: wiki for prod, wiki-<env> for other environments
```

Before you deploy:

1. In the Tailscale admin console, turn on MagicDNS and HTTPS certificates.
2. Create an auth key. A reusable key with a tag is the most practical choice.
3. Give huck the key as the secret `TS_AUTHKEY`, for example in `.env.prod`.

huck starts a Tailscale container for the environment. It joins the tailnet as its own device, serves HTTPS with a Tailscale certificate, and sends requests to Caddy on an internal port. Caddy then routes them like any other request, so tailnet apps get the same deploys with no downtime. The server itself does not need Tailscale.

To use a different device name, set `tailnet.hostname`. If you also set `host`, the app is public at that host as well. When you destroy the environment, the device stays in your Tailscale admin console until you remove it there.

## Workers and background services

Workers run extra commands from the same image, with the same env and volumes:

```yaml
workers:
  jobs:
    command: ./bin/worker --queue default
```

New workers start after the new main container is live. The old workers stop while the old main container drains, so for a few seconds both versions can run.

For an app with no web traffic, set `route: false`:

- If the app has workers, the workers are the whole app. A deploy checks that each one stays up for 5 seconds.
- If the app has no workers, huck runs one main container and checks that it stays up for 5 seconds.

## Deploy from GitHub Actions

`huck init` can write this workflow for you:

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency:
  group: deploy-prod
  cancel-in-progress: false
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: gridcell/huck@v1
        with:
          env: prod
          ssh-key: ${{ secrets.HUCK_SSH_KEY }}
          known-hosts: ${{ secrets.HUCK_KNOWN_HOSTS }}
        env:
          SESSION_KEY: ${{ secrets.SESSION_KEY }}
```

Add these repository secrets:

- `HUCK_SSH_KEY`: a private key that can log in to the server
- `HUCK_KNOWN_HOSTS`: the output of `ssh-keyscan <server>`
- one secret for each name under `secrets:` in `huck.yml`

The runner builds the image for the server's architecture and sends it to the server. The action sets up QEMU, so an amd64 runner can build for an arm64 server. Emulated builds are slower. For an arm64 server, `runs-on: ubuntu-24.04-arm` builds natively. To build in CI and pull from a registry, set `image.registry` and push the image before the deploy step. The tag defaults to the commit SHA. `huck init` writes these steps when you choose a registry.

| Input | Default | Description |
|---|---|---|
| `command` | `deploy` | Any huck command, for example `rollback`. |
| `env` | `prod` | Environment. |
| `config` | `huck.yml` | Path to the config file. |
| `args` | | Extra arguments, for example `--tag v1.2.3`. |
| `ssh-key` | required | Private SSH key. |
| `known-hosts` | | Server host keys. If empty, the key is accepted on first use. |
| `version` | `latest` | huck version to install. |

## Commands

| Command | What it does |
|---|---|
| `huck init` | Writes `huck.yml` from your answers. |
| `huck setup` | Installs Docker, Caddy, huck and the backup timer on the server. Safe to run again. |
| `huck deploy` | Builds or pulls the image and deploys it. |
| `huck rollback [release]` | Deploys the previous release, or the given one. Does not run hooks. |
| `huck redeploy` | Recreates the live containers, for example to apply new secrets. |
| `huck status [--all]` | Shows health, release and address of each environment. |
| `huck history [--all]` | Shows past deploys. |
| `huck logs [-f] [--worker W]` | Shows container logs. |
| `huck logs --deploy[=ID]` | Shows the log of the latest deploy, or of deploy `ID`. |
| `huck exec [-- cmd]` | Runs a command in the live container. The default is `sh`. |
| `huck run -- cmd` | Runs a one-off container with the app's image, env and volumes. |
| `huck restart` | Restarts the live containers. |
| `huck secrets set/list/unset` | Manages secrets on the server. |
| `huck backup create/list/restore` | Manages backups. |
| `huck destroy [--volumes]` | Removes an environment. Volumes and secrets stay unless you pass `--volumes`. Backups always stay. |
| `huck prune` | Removes old images, releases and history on the server. Deploys also do this. |
| `huck ui` | Opens the dashboard. |
| `huck config` | Prints the config of an environment with defaults filled in. |

Global flags: `-e` selects the environment, `-c` selects the config file, and `--server` overrides the server.

To pass extra options to `ssh`, set `HUCK_SSH_OPTS`, for example `HUCK_SSH_OPTS="-i ~/.ssh/deploy_key"`. huck uses your system `ssh`, so settings in `~/.ssh/config` apply.

## Dashboard

```sh
huck ui
```

The dashboard shows every app on the server, with health, containers, CPU and memory, deploy history and logs, live container logs, backups, and disk space. You can restart, redeploy, roll back, back up and restore from it.

It runs on the server and listens on `127.0.0.1` only. `huck ui` opens an SSH tunnel to it and opens your browser with a one-time token. The dashboard stops when you press Ctrl-C.

If `huck ui` reports that the tunnel did not open, set `AllowTcpForwarding yes` in the server's `/etc/ssh/sshd_config`. Alpine Linux turns it off by default.

## How a deploy works

1. huck takes a lock for the environment. A second deploy to the same environment fails at once.
2. It builds the image and sends it to the server, or the server pulls it. If the server already has an identical image, nothing is sent.
3. It creates missing volumes and copies assets into them.
4. It runs the `pre_deploy` hook.
5. It starts the new container next to the old one and waits for the health check. If the container crashes or the check times out, huck removes the new container. The old one keeps serving, and the deploy fails with the last log lines.
6. It points Caddy at the new container. Caddy reloads without dropping connections.
7. It starts the new workers.
8. It waits for the drain period, then stops the old containers.
9. It records the result and the deploy log, and prunes old releases.

## Files on the server

```
/var/lib/huck/
  bin/huck                         huck itself
  state.db                         deploy history, environments, backups (SQLite)
  caddy/caddy.json                 Caddy config, written by huck
  apps/<app>/<env>/secrets.env     secrets (mode 0600)
  apps/<app>/<env>/releases/       assets and env file of each kept release
  apps/<app>/<env>/deploys/        deploy logs
  backups/<app>/<env>/             volume backups
```

Containers are named `<app>-<env>-<release>`. A release ID is the UTC time of the deploy, for example `20261203164655`. All containers, Caddy included, share the Docker network `huck`. Caddy's admin API listens only inside its own container, so apps cannot change routes.

## Development

```sh
make test     # go vet and go test
make build    # static binary in ./huck
make          # huck plus huck-linux-amd64 and huck-linux-arm64
sudo make install
```

A dev build installs itself on a server with the same OS and architecture. For other servers it uploads `huck-linux-<arch>` from its own directory. If that file is missing, pass a server binary with `--binary`.

To try huck on one machine, set `server: local` and point `HUCK_DATA_DIR` at a scratch directory. `huck setup --skip-system --http-port 8080 --https-port 8443` starts Caddy on other ports. Use `domain: localhost`: Caddy serves `*.localhost` with its own local certificate authority.

Release builds must be static (`CGO_ENABLED=0`) so they run on any Linux server. The Makefile and GoReleaser config do this.
