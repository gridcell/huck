---
name: huck-config
description: Write or fix a huck.yml deploy config for a project, based on its Dockerfile, docker-compose files, .env files and source code. Use when the user wants to deploy an app with huck, set up or edit huck.yml, move from docker-compose to huck, or when a huck deploy fails because of config (missing env vars or secrets, failed health checks, lost data, wrong port).
---

# Configure huck.yml for a project

huck deploys one Docker image per app to a server over SSH. Caddy routes traffic and gets HTTPS certificates. Each project has one `huck.yml` next to its `Dockerfile`. This skill helps you write a `huck.yml` that works on the first deploy.

## Workflow

1. **Inspect the project.** Use the checklist in [What to look for](#what-to-look-for). Do not guess when the project tells you the answer.
2. **Ask only for facts the project cannot tell you.** Usually these are the server (`server`), the domain, and whether the app is public or tailnet-only. If a `huck.yml` already exists, keep its `server` and `domain`.
3. **Write the smallest config that works.** Leave out keys whose defaults are correct. Add a short comment only where a value is not obvious.
4. **Check the config.** Run `huck config` (add `-e <env>` for other environments). It prints the resolved config with defaults filled in, or shows validation errors. It does not connect to the server.
5. **Report.** Tell the user what you inferred and where it came from, which secrets must have values, and anything you could not decide.

Never print, copy or log secret values. To see which keys a `.env` file holds, strip the values, for example `sed -E 's/=.*/=<redacted>/' .env.prod`.

## What to look for

| Question | Where to look |
|---|---|
| Port the app listens on | `EXPOSE` and `CMD`/`ENTRYPOINT` in the Dockerfile (`--port`, `-p`, `--bind`), `PORT` env defaults, framework defaults (uvicorn/FastAPI 8000, gunicorn 8000, Flask 5000, Django 8000, Node/Express 3000, Next.js 3000, Rails 3000, Go often 8080). Use the port **inside the container**, not a host port from docker-compose `ports:`. |
| Health check path | Routes such as `/health`, `/healthz`, `/up`, `/api/health`, `/ping`. A custom path must return 2xx or 3xx without login. If there is none, keep the default `/`, which accepts any status below 500. |
| Environment variables the app needs | Settings classes (pydantic `BaseSettings`, `os.environ[...]`, `os.getenv`, `process.env.X`, `ENV.fetch`, `viper`, `envconfig`), `.env.example`, `.env.*.example`, docker-compose `environment:` and `env_file:`. Note which variables are required (no default) and which are optional. |
| Persistent data | docker-compose `volumes:`, SQLite paths (`sqlite:///...`, `*.db`), upload directories, `VOLUME` in the Dockerfile. |
| Background processes | Other docker-compose services that use the same image, `Procfile` entries other than `web`, Celery/RQ/Sidekiq/cron commands. |
| Migrations | Alembic, Django `migrate`, Prisma, Rails `db:migrate`, goose, and similar tools. |
| Image source | A CI workflow that pushes to a registry (ghcr.io, ECR, Docker Hub) means `image.registry`. Otherwise huck builds locally. |
| Container user | `USER` in the Dockerfile. This matters for volume ownership. |

## Mapping the project to huck.yml

### Environment variables and secrets

This is the most common cause of failed deploys.

- **Non-secret values** that are the same in every deploy go under `env:` in `huck.yml`. They are stored in the deploy history and shown by `huck config`.
- **Secret values**, and values that differ per machine, go under `secrets:` as names only. Never put a secret value in `huck.yml`.
- On deploy, huck reads each listed secret from an environment variable with the same name. If there is none, it reads `.env.<environment>` next to `huck.yml` (for example `.env.prod`).
- **huck reads only the keys listed under `secrets:`.** It ignores every other key in `.env.<environment>` without a warning. A key that is in `.env.prod` but not listed never reaches the container. The usual symptom is that the app exits at startup with "field required", "KeyError", "missing environment variable", or something similar.
- **A listed secret with no value stops the deploy** before anything changes. Do not list optional variables that are empty on purpose. Leave them out, or give them a default under `env:`.
- Values cannot contain newlines (Docker env file limit). For PEM keys and similar values, use base64 or a file in a volume.
- `huck init` adds `.env.*` to `.gitignore`. Check that real `.env` files are ignored.
- After `huck secrets set`, the user must run `huck redeploy` to apply the new values.

To build the `secrets:` list, compare the variables the app reads with the keys in `.env.<environment>`. List every required variable. Leave out variables that only docker-compose or the old hosting setup used (host ports, image tags, compose project names).

### Volumes and data paths

- `volumes:` maps a name to an absolute mount path inside the container: `data: /app/data`.
- **Every path the app writes to must be inside a volume mount.** Check that database URLs, upload directories and similar settings point inside the mount path. Data written anywhere else is lost on the next deploy, because every deploy starts a new container.
- When huck creates a volume, it copies in the files and ownership the image has at the mount path. If the Dockerfile has `USER app`, the image must create the mount directory and give it to that user (`RUN mkdir -p /app/data && chown app /app/data`). Otherwise the app cannot write to the volume.
- For a starter database or config files, use `assets:` (`mode: seed` copies a file only if it is missing, and `mode: sync` copies on every deploy).
- If the app uses SQLite, add a backup with a `before` command that makes a consistent copy:

  ```yaml
  backup:
    schedule: daily
    before: sqlite3 /app/data/app.db ".backup /app/data/app.db.bak"
  ```

  This requires `sqlite3` in the image. If it is not in the image, use `consistency: stop` instead.

### Other mappings

- Migrations go in `hooks.pre_deploy`, for example `alembic upgrade head`. This runs once in a one-off container before traffic moves. If it fails, the deploy stops.
- Background processes go under `workers:`, each with a `command`. Workers use the same image, env, secrets and volumes.
- For an app with no web traffic (only a worker or a bot), set `route: false`. Then `port` is not required.
- An internal tool that should not be on the public internet should use `tailnet: true` and needs the secret `TS_AUTHKEY`. Then `domain` is not required.
- For a staging environment with a simple login, use `basic_auth` with a `password_secret`.
- For images that CI pushes, set `image.registry` without a tag. CI passes the tag with `huck deploy --tag`, or huck uses the git commit SHA.
- `command` replaces the image's default command. Set it only if the Dockerfile `CMD` is wrong for production. A string runs with `sh -c`, and a list runs as is.
- Other apps on the same server can reach this app at `<app>-<env>:<port>` on the shared Docker network. To run a database next to the app, deploy it as a separate huck app with `route: false`, or use a managed database.
- Every container also gets `HUCK_APP`, `HUCK_ENV` and `HUCK_RELEASE`.

## Reference

Minimal config:

```yaml
app: blog                    # lowercase letters, digits, dashes
server: deploy@203.0.113.10  # SSH destination, a host from ~/.ssh/config, or "local"
domain: example.com          # prod: blog.example.com, other envs: <env>.blog.example.com
port: 8080                   # port inside the container
```

| Key | Default | Notes |
|---|---|---|
| `app`, `server` | required | |
| `domain` / `host` | | One is required for public routed apps. `host` overrides the default hostname. |
| `port` | required if routed | |
| `route` | `true` | `false` for apps with no web traffic. |
| `tailnet` | | `true` or `{hostname, auth_key_secret}`. The auth key secret defaults to `TS_AUTHKEY`. |
| `basic_auth` | | `{user, password_secret}`. |
| `image.build` / `image.dockerfile` | `.` / `Dockerfile` | Relative to `huck.yml`. |
| `image.registry` | | No tag. Setting this turns off local builds. |
| `image.username` / `image.password_secret` | | Login for a private registry. |
| `command` | image `CMD` | String or list. |
| `healthcheck.path` / `.timeout` / `.interval` | `/` / `30s` / `1s` | |
| `restart.attempts` | `5` | `0` means always restart. |
| `resources.memory` / `.cpus` | none | For example `512m` and `"1"`. |
| `strategy` | `rolling` | `recreate` stops the old container first. Use it when two copies cannot run at the same time, for example with SQLite writers or singleton schedulers. |
| `drain` / `stop_timeout` | `10s` / `10s` | |
| `keep_releases` | `5` | |
| `volumes` | | `name: /absolute/path` |
| `assets` | | `{src, dest, volume, mode: seed\|sync, owner}` |
| `env` | | Plain values. |
| `secrets` | | Names only. |
| `hooks.pre_deploy` | | |
| `workers.<name>.command` | | Plus optional `resources`. |
| `backup` | | `{volumes, schedule: hourly\|daily\|weekly\|cron, keep: 7, before, consistency: none\|stop, s3: {bucket, endpoint, prefix, region}}` |
| `environments.<env>` | | Overrides for one environment. Maps merge, and other values replace. `backup: false`, `tailnet: false` and `basic_auth: false` turn a feature off. |

If there is no `environments` key, the only environment is `prod`. Commands use `prod` when `-e` is not given.

## Before you finish

- `huck config` runs without errors for each environment.
- Every required app variable is under `env:` or `secrets:`.
- Every listed secret has a value in `.env.<env>` or in CI, or the user knows to run `huck secrets set`.
- Every path the app writes to is inside a volume.
- `port` is the port inside the container, and the health check path exists and does not need a login.
- With a non-root `USER`, the image creates the volume mount directories and gives them to that user.
- With `strategy: rolling`, two copies of the app can run side by side for a few seconds. If they cannot, use `recreate`.
