# Architecture

| Program | Does | Talks to |
|---|---|---|
| API server (`cmd/api`) | everything that decides something | Docker or Kubernetes, runner, proxy |
| Runner (`cmd/runner`) | executes pipelines; optional, the API server can do it itself | Docker |
| Proxy (`cmd/proxy`) | routes, weights, certificates | the deployed containers |
| nexusctl (`cmd/cli`) | command line | API server |
| Dashboard (`frontend`) | browser | API server |

## API server

`internal/api` checks who asks and what they may do, and hands over to `internal/platform`. That
package holds the state in memory and writes it to `state.json` after every change, by replacing
the file. Rollouts and pipeline runs are goroutines; there is at most one rollout per environment.

A restart does not touch deployed services. Runs and rollouts that were interrupted are marked as
failed; when the server is stopped in an orderly way, a rollout first restores the old version.
Afterwards the server finds its containers again by the IDs it has written down. After a crash in the
middle of a rollout it starts the replicas of the old version again that are missing or were stopped,
and tries that until it succeeds. Containers of other versions that somebody has stopped by hand stay
as they are; changing the number of replicas starts them again.

Every container carries the ID of its deployment as a label. A container whose deployment is known
but no longer uses it is removed by the next check: what a crash has left, or what Docker could not
remove in time.

Builds are deployed in the order of their run numbers, not in the order in which they end. A build
that finds a rollout in progress waits for its end, and only the newest one that waits is deployed.

Every ten seconds it probes all containers, reads their CPU and memory use, evaluates the alerts
(30 seconds of trouble raise one), removes expired previews and sends all routes to the proxy, which
does not store them.

Changes are announced over a WebSocket. A message only says which project has changed; the
dashboard then loads the data, so every permission check happens in one place.

## Pipeline run

1. Create a volume and clone the repository into it, in a container of `alpine/git`.
2. Read `nexusops.yaml` from it, check it and the trigger.
3. Run the steps. Their output goes to memory and, at the end, to a file.
4. Stream the build context out of the volume into a Docker build.
5. Remove containers, networks and the volume.

The API server follows a separate runner by asking for news every second. A runner that does not
answer for a minute counts as lost.

## Security

- Whoever can use the Docker socket is root on the machine. API server and runner have it; keep
  them away from other people. The runner and the admin address of the proxy only accept requests
  with their token and refuse to start without one.
- Every address of the API but health, metrics, sign-in and webhooks needs a session or an API key.
  A project somebody may not see looks like one that does not exist.
- Variables are encrypted with AES-256-GCM, API keys are stored as HMAC-SHA256, sessions only live
  in memory. The key lies next to the state file unless `NEXUS_SECRET_KEY` is set. Containers get
  the variables in clear, as always with Docker.
- Webhooks need a valid signature (GitHub) or token (GitLab). An empty secret refuses all.
- Sign-in uses a state value tied to the browser, and the account number of the provider, so that a
  login name that changes hands gives nobody access.
- The session token of the dashboard is kept in the local storage of the browser.
- `/metrics` is open and names projects. Do not publish it if that matters.
- The proxy drops the forwarding headers a visitor sends and only makes certificates for names that
  lead to a service.
