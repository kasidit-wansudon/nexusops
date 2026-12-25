# Getting started

Installation is described in the [README](../README.md). This page covers what comes after.

## From a push to a running service

1. Add a `nexusops.yaml` to the repository (`nexusctl init`) with `deploy.on_success: staging`.
2. Create the project: `nexusctl project create --repo https://github.com/you/shop.git`.
3. Set `NEXUS_WEBHOOK_SECRET` (Compose: `WEBHOOK_SECRET`) and add a webhook to the repository:

   | | GitHub | GitLab |
   |---|---|---|
   | Address | `https://api.example.com/api/v1/webhooks/github` | `https://api.example.com/api/v1/webhooks/gitlab` |
   | Content type | `application/json` | |
   | Secret | the webhook secret | the webhook secret as secret token |
   | Events | pushes, pull requests | push, merge request events |

A push to the branch of the project now runs the pipeline and deploys the image. Webhooks are
matched by the address of the repository; without a secret all of them are refused.

For previews, add `pull_request` to the trigger:

```yaml
pipeline:
  trigger:
    events: [push, pull_request]
```

Pull request 7 of `shop` is then published as `shop-pr-7.<domain>` until it is closed or
`NEXUS_PREVIEW_TTL` is over. Pull requests from forks are not built.

## Sign-in with GitHub or GitLab

1. Create an OAuth app. Callback address: `<NEXUS_PUBLIC_URL>/auth/github/callback`
   (or `/auth/gitlab/callback`; GitLab scope `read_user`).
2. Set client ID and secret.
3. Say who may come in, with `NEXUS_ALLOWED_USERS=github:alice=owner,gitlab:bob=developer` or on
   the page Team. Nobody else gets in.

Users in `NEXUS_ALLOWED_USERS` get the role named there again at every start.

## Roles

| | viewer | developer | admin | owner |
|---|:-:|:-:|:-:|:-:|
| see projects, logs, names of variables | x | x | x | x |
| create and change projects, run pipelines, deploy, scale | | x | x | x |
| roll back, stop, read and set variables, run another pipeline file, delete projects, settings | | | x | x |
| manage users, teams and access | | | | x |

A user has one role on the platform, for all projects, and can have a higher one in a project or
through the team of a project. Whoever creates a project owns it.

API keys are valid for one year. That includes the admin key the server makes at its first start; when
it has expired, the next start makes a new one and prints it.

Somebody who may deploy can deploy an image that prints the variables. Give the role developer
only to people who may know them.

## Settings of the API server

| Variable | Default | |
|---|---|---|
| `NEXUS_SERVER_HOST`, `NEXUS_SERVER_PORT` | `127.0.0.1`, `8080` | |
| `NEXUS_DATA_DIR` | `./data` | state, artifacts, cache, logs of pipelines |
| `NEXUS_PUBLIC_URL` | `http://localhost:<port>` | address for browsers |
| `NEXUS_FRONTEND_URL` | `http://localhost:3000` | address of the dashboard |
| `NEXUS_ADMIN_KEY` | made at the first start | at least 24 characters, starting with `nxo_`; valid as long as it is set |
| `NEXUS_SECRET_KEY` | `secret.key` in the data directory | encrypts variables; changing it makes them unreadable |
| `NEXUS_SESSION_TTL` | `24h` | |
| `NEXUS_WEBHOOK_SECRET` | | |
| `NEXUS_ALLOWED_USERS` | | `github:login=role,...` |
| `NEXUS_GITHUB_CLIENT_ID`, `NEXUS_GITHUB_SECRET` | | |
| `NEXUS_GITLAB_CLIENT_ID`, `NEXUS_GITLAB_SECRET`, `NEXUS_GITLAB_URL` | `https://gitlab.com` | |
| `NEXUS_PROVIDER` | `docker` | or `kubernetes`; `deploy.provider` wins |
| `NEXUS_DOCKER_NETWORK` | | network for the containers, when NexusOps runs in containers too |
| `NEXUS_KUBECONFIG` or `NEXUS_K8S_IN_CLUSTER=true`, `NEXUS_K8S_NAMESPACE` | `default` | |
| `NEXUS_PROXY_URL`, `NEXUS_PROXY_TOKEN` | | admin address and token of the proxy |
| `NEXUS_BASE_DOMAIN`, `NEXUS_BASE_SCHEME` | , `http` | services are published below this domain |
| `NEXUS_RUNNER_URL`, `NEXUS_RUNNER_TOKEN` | | use a separate runner |
| `NEXUS_MAX_CONCURRENT_RUNS` | `2` | |
| `NEXUS_CANARY_INTERVAL`, `NEXUS_PREVIEW_TTL` | `30s`, `72h` | |
| `NEXUS_SLACK_WEBHOOK_URL`, `NEXUS_DISCORD_WEBHOOK_URL` | | |
| `NEXUS_NOTIFY_WEBHOOK_URL`, `NEXUS_NOTIFY_WEBHOOK_SECRET` | | JSON by POST, signed in `X-Signature-256` |

Docker itself is found through the usual `DOCKER_HOST`.

## Settings of the proxy

| Variable | Default | |
|---|---|---|
| `PROXY_TOKEN` | required | |
| `PROXY_HTTP_ADDR`, `PROXY_HTTPS_ADDR`, `PROXY_ADMIN_ADDR` | `:80`, `:443`, `127.0.0.1:8082` | |
| `PROXY_BASE_DOMAIN` | | without it the first label of any name counts |
| `PROXY_STATIC_ROUTES` | | `api=api:8080,app=frontend:3000` |
| `PROXY_DEFAULT_TARGET` | | for names without a service |
| `PROXY_TLS` | `off` | `files`: `<dir>/<name>/cert.pem` and `key.pem`, read again when they change, self-signed if missing (`_wildcard.example.com` holds the one for `*.example.com`); `acme`: Let's Encrypt |
| `PROXY_CERT_DIR`, `PROXY_ACME_EMAIL` | `./data/certs` | |
| `PROXY_RATE_LIMIT` | `100` | requests per second and client address |

## Settings of the runner and the dashboard

`RUNNER_TOKEN` (required), `RUNNER_ADDR` (`127.0.0.1:8081`), `RUNNER_DATA_DIR`
(`./data/runner`), `RUNNER_MAX_CONCURRENT` (`2`). The runner needs Docker; API server and runner
must use the same Docker host, otherwise the built images are missing where they are deployed.

The dashboard only needs `NEXUS_API_URL` (`http://localhost:8080`), read at every start.

## Kubernetes

```bash
kubectl apply -f deploy/k8s/namespace.yaml
kubectl -n nexusops create secret generic nexusops-secrets \
  --from-literal=NEXUS_ADMIN_KEY="nxo_$(openssl rand -hex 32)" \
  --from-literal=NEXUS_SECRET_KEY="$(openssl rand -hex 32)"
# change the domains in configmap.yaml and ingress.yaml, then
kubectl apply -f deploy/k8s/
```

The cluster needs a default StorageClass and an ingress controller that is the default class.
`deploy/terraform` creates an EKS cluster with a network and two image repositories. It costs
money from the first minute; look at `terraform plan` first.
