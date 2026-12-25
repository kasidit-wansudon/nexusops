# nexusops.yaml

`nexusctl validate` checks the file. A complete example:

```yaml
name: shop                  # required, the name of the project
version: "1.0"              # required

pipeline:
  trigger:                  # for webhooks; default: pushes to the branch of the project
    events: [push, pull_request]
    branches: [main, "release-*"]   # for pull requests: the branch they go to
  stages:
    - name: test
      steps:
        - name: unit
          image: golang:1.26
          commands:
            - go test ./...
          env:
            LOG_LEVEL: debug
          cache:
            key: go-${CHECKSUM:go.sum}
            paths: [/go/pkg/mod]
          artifacts:
            paths: [coverage.out]
          timeout: 10m
        - name: integration
          image: golang:1.26
          commands:
            - go test -tags integration ./...
          services:
            - name: db
              image: postgres:17
              env: {POSTGRES_PASSWORD: test}
          retry: 1
    - name: audit
      depends_on: [test]
      steps:
        - name: vulnerabilities
          image: golang:1.26
          commands:
            - go run golang.org/x/vuln/cmd/govulncheck@latest ./...
          allow_failure: true

build:                      # leave the section out to build no image
  dockerfile: Dockerfile
  context: .

deploy:
  on_success: staging       # leave out to deploy by hand
  provider: docker          # or kubernetes; default: the setting of the server
  strategy: rolling         # rolling, blue-green or canary
  replicas: 2
  port: 8080
  health_check:
    path: /health
    interval: 10s
    timeout: 5s
    retries: 6
  resources:
    cpu: 500m
    memory: 256Mi
  env:
    APP_ENV: production
    DATABASE_URL: ${DATABASE_URL}
```

## Pipeline

The repository is cloned into a volume that all steps see as `/workspace`, their working
directory. Every step runs its commands with `/bin/sh -e` in a fresh container of its image, so
the image needs a shell. What a step writes into `/workspace` is there for the next one.

**Order.** Stages without `depends_on` start together. The steps of a stage run one after the
other; steps with `parallel: true` run first and together. `depends_on` of a stage names stages. A
step can have `depends_on` too: it may name a stage, or a step of another stage, and then its whole
stage waits. After a failure the rest of the stage and everything later is skipped.

**Step.** `name`, `image` and `commands` are required. `allow_failure` lets the pipeline go on,
`retry` repeats a failed step, `timeout` ends it.

**Variables.** Steps get the variables of the environment `build` (`nexusctl env set -e build
NAME=VALUE`), whose values are hidden in the output from six characters on, then `env`, and these:
`CI`, `NEXUSOPS_PROJECT`, `NEXUSOPS_RUN_ID`, `NEXUSOPS_BRANCH`, `NEXUSOPS_COMMIT_SHA`.

**Services** run beside a step in the same network under their name. NexusOps does not wait until
they are ready; the commands have to.

**Cache.** `paths` are restored before the step and saved after it, if it succeeded. `key` can use
`${CHECKSUM:file}`, `${BRANCH}` and `${COMMIT}`. Projects never share a cache. All caches together
take up to 5 GB, the ones not used for longest go first. A plain list of paths works too.

**Artifacts** can be downloaded from the page of the run for seven days. A directory becomes a tar
archive. A path that does not exist makes the step fail.

## Build

After all stages the Dockerfile is built from the workspace, on the Docker host of the runner. The
image is called `nexusops/<project>:<first 12 characters of the commit>`. It is not pushed to a
registry, and an image with a name of this kind is never pulled from one, because the same name in a
public registry can belong to somebody else. On Kubernetes it has to be on the nodes already.

## Deploy

`nexusctl deploy` and `on_success` use this section. `on_success` names the environment for runs of
the branch of the project; pull requests go to a preview `pr-<number>` instead.

**health_check.** A GET request to `path` has to answer with a status from 200 to 299. A new
container has `interval` x `retries` to get there. Without the section the path is `/health`.

**env** and the variables of the environment are given to the containers; for the same name the
variable of the environment wins. `${NAME}` is replaced by such a variable, and a deployment that
uses one that is not set is refused. A preview is an environment of its own: a file with `${NAME}`
gets none until the variable is set for `pr-<number>` (`nexusctl env set -e pr-7 NAME=VALUE`) and the
run is started again.

**resources** are the upper limits.

**Names.** The environment `production` is published as `<project>.<domain>`, any other as
`<project>-<environment>.<domain>`.
