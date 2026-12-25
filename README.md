# NexusOps

A small, self-hosted platform that takes a git repository to a running service: it runs the
pipeline, builds the image, deploys it without downtime, routes the traffic and watches the
result. Written in Go, with a Next.js dashboard and a command line client.

**State:** version 1, for one server and a small team. It is tested against a stand-in for the
Docker API and a real Kubernetes API server, but it has **not been used in production yet** and
not been run against a real Docker daemon since the rewrite of December 2026. Read
[what it does not do](#what-it-does-not-do) before you rely on it.

## What it does

- **Pipelines** from a `nexusops.yaml` in the repository: steps in containers, stages with
  dependencies, services, cache, artifacts, retries, and a Docker image at the end.
- **Deployments** to Docker: rolling, blue-green or canary. A version that fails its health
  check gets no traffic and the running version stays. Rollback, scaling, promotion from one
  environment to the next. On Kubernetes: rolling.
- **Webhooks** of GitHub and GitLab: a push builds and deploys, a pull request gets a preview
  environment that disappears when it is closed.
- **Proxy**: `shop.example.com` leads to the containers of the project `shop`, with weights for
  canary, a second try when a container is gone, rate limits, and certificates from Let's Encrypt.
- **Watching**: health, CPU, memory and logs of every service, alerts to Slack, Discord or a
  webhook, metrics for Prometheus.
- **Access**: sign-in with GitHub or GitLab for listed users, API keys that can be limited to a
  project and to permissions, four roles for the platform, a project or a team, an activity log.

```
            nexusctl / dashboard / webhooks
                         |
                    API server ----- state file, artifacts, logs
                    |        \
             (runner)         routes
                |                \
             Docker  <--------  proxy  <---- visitors
```

## Start with Docker Compose

You need Docker with Compose, and ports 80 and 443.

```bash
git clone https://github.com/kasidit-wansudon/nexusops.git
cd nexusops
cp .env.example .env
# Fill in PROXY_TOKEN (openssl rand -hex 32). On Linux also set DOCKER_GID.
docker compose up -d --build
docker compose logs api     # shows the admin key, once
```

Open http://app.localhost and sign in with the key. For a real domain set `BASE_DOMAIN`,
`PUBLIC_SCHEME=https` and `PROXY_TLS=acme`, and let `*.your-domain` lead to the server.

The API server needs `/var/run/docker.sock`. Whoever controls NexusOps therefore controls the
machine: do not run it next to things its users must not touch.

## Start from source

You need Go 1.26, Node.js 22 and a running Docker.

```bash
make build
PROXY_TOKEN=change-me PROXY_BASE_DOMAIN=localhost PROXY_HTTP_ADDR=127.0.0.1:8000 \
  ./bin/nexusops-proxy &
NEXUS_PROXY_URL=http://127.0.0.1:8082 NEXUS_PROXY_TOKEN=change-me \
  NEXUS_BASE_DOMAIN=localhost:8000 ./bin/nexusops-api      # prints the admin key

make frontend-install frontend-dev                          # http://localhost:3000
```

The proxy is optional. Without it a service is reachable on a port of 127.0.0.1 that changes with
every version, and canary is not available.

## Deploy something

```bash
go install github.com/kasidit-wansudon/nexusops/cmd/cli@latest   # installs "cli"; or use bin/nexusctl
nexusctl login http://localhost:8080

cd your-project
nexusctl init --template go        # writes nexusops.yaml; also: node, laravel
nexusctl validate
nexusctl project create --repo https://github.com/you/your-project.git
nexusctl pipeline trigger --follow # runs what is pushed, not your working copy
nexusctl deploy --image nexusops/your-project:<commit>

nexusctl status
nexusctl logs --follow
nexusctl env set DATABASE_URL=postgres://...
nexusctl promote staging production
nexusctl rollback
```

With `deploy.on_success: staging` in `nexusops.yaml` a successful run deploys by itself.
[examples/](examples) holds two small services to try it with,
[docs/pipeline-spec.md](docs/pipeline-spec.md) describes the file.

## Documentation

- [Getting started](docs/getting-started.md): webhooks, sign-in, all settings
- [nexusops.yaml](docs/pipeline-spec.md)
- [Deployment strategies](docs/deployment-strategies.md)
- [Architecture and security](docs/architecture.md)
- [HTTP API](docs/api.md)

## Development

```bash
make test            # Go, with race detector; needs git, but no Docker
make lint            # golangci-lint 2.x
make vuln
make frontend-lint frontend-test frontend-build
```

The tests in `internal/api` start a complete installation (API server, proxy, runner) and go
through it over HTTP: from a webhook to a running service, failed deployments, rollback, a
restart, and every address with every role. `internal/pkg/docker/dockertest` plays Docker.

| Path | |
|------|---|
| `cmd/` | the four programs: API server, runner, proxy, nexusctl |
| `internal/api`, `internal/platform` | HTTP interface and the core behind it |
| `internal/pipeline` | parser, runner, cache, artifacts, remote runner |
| `internal/deploy` | strategies, Docker and Kubernetes |
| `internal/proxy` | routes, load balancing, rate limit, certificates |
| `frontend/` | dashboard |
| `deploy/` | Dockerfiles, Kubernetes manifests, Terraform for an EKS cluster |

The CI workflow is switched off for now: its lint job uses golangci-lint 1, which cannot read Go
1.26, so it can never pass (on 25 December 2026 all other jobs that ran did). Once it uses golangci-lint
2, a push to `main` will also push the images to ghcr.io. The release workflow for tags `v*` builds the
wrong path for nexusctl, so there is no release yet.

## What it does not do

- One server only. The state is one JSON file (`state.json`); there is no database and no second
  API server that takes over. Back up the data directory, with `secret.key`.
- It clones without a password: private repositories only work if the runner's Docker host needs
  none.
- Pipelines need Docker, also when services run on Kubernetes. Then run `nexusops-runner` on a
  Docker host, and build images in a way the cluster can pull them: NexusOps does not push images
  to a registry.
- Steps are containers without access to Docker, but not a sandbox for strangers' code. Pull
  requests from forks are not built.
- Logs of services stay in memory (the last 20,000 lines of each, at most 64 MB); output of
  pipelines is kept for 100 runs per project, the last 50,000 lines and 64 MB of each. A line longer
  than 16 KB comes in pieces.
- The manifests in `deploy/k8s` are checked against the Kubernetes schemas and the Terraform
  code with `terraform validate`; neither has been applied to a real cluster.

## License

MIT, see [LICENSE](LICENSE).
