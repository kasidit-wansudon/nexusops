# Deployment strategies

Set with `deploy.strategy` or `nexusctl deploy --strategy`. For all of them:

- A new container only gets traffic once it is healthy.
- If a container does not become healthy, the new ones are removed, the old version serves all of
  the traffic in its full size, and the deployment is marked as failed with the reason.
- The first version of an environment simply starts.

## rolling (default)

One by one: start a new container, wait until it is healthy, add it to the route, remove an old one.
Needs room for one more container. For a while both versions answer.

If a later container fails, the old ones that are already gone are started again. Those get the
variables of this moment. When not a single old one can be started, for example because the disk is
full, the healthy new ones stay: the new version is then active, degraded and shows the error.

## blue-green

Starts all new containers beside the old ones, switches all traffic at once when every one of them
is healthy, and removes the old ones five seconds later. Needs room for both versions, but a
visitor never sees them mixed.

## canary

Sends 10% of the traffic to the new version, then 40%, 70% and 100%, `NEXUS_CANARY_INTERVAL`
(30 seconds) apart. The number of new containers grows with the share. Before every step the new
containers must still be healthy; if not, all traffic goes back.

The decision rests on the health check alone, not on error rates or response times. Canary needs
the NexusOps proxy, which splits the traffic.

## Kubernetes

Only `rolling`: Kubernetes replaces the pods itself, with `maxUnavailable: 0` and `maxSurge: 1`.
When the new pods do not become ready in time, NexusOps applies the previous version again.

## Going back

```bash
nexusctl rollback              # to the last version that worked
nexusctl rollback --to v3      # to a certain one
```

A rollback is a deployment of the old image with the old settings, under a new version number and
with today's variables. The old image must still be on the Docker host or in its registry. It is
never started by itself for a version that was healthy at first and fails later: that raises an
alert.
