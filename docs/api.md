# HTTP API

Requests carry `Authorization: Bearer <API key or session token>`. Answers are JSON; errors look
like `{"error": "..."}` with status 400, 401, 403, 404 or 409. `202` means that something has been
started: ask for its state afterwards.

| | Permission |
|---|---|
| `GET /health`, `GET /ready`, `GET /metrics` | open |
| `GET /auth/providers`, `GET /auth/{github,gitlab}` | open |
| `POST /api/v1/webhooks/{github,gitlab}` | signature |
| `GET /ws` | session or unlimited key, as subprotocols `nexusops, <token>` |

All of the following start with `/api/v1`.

| | Permission |
|---|---|
| `GET /me`, `POST /logout` | |
| `GET, POST /api-keys`, `DELETE /api-keys/{id}` | own keys |
| `GET /users` | project.read |
| `POST /users`, `PATCH, DELETE /users/{id}` | team.manage |
| `GET /teams` | own teams, all with team.manage |
| `POST /teams` | team.manage |
| `POST /teams/{id}/members`, `PATCH, DELETE /teams/{id}/members/{member}` | team.manage or owner of the team |
| `GET /projects` | shows what you may see |
| `POST /projects` | project.write |
| `GET /projects/{p}` | project.read |
| `PATCH /projects/{p}` | project.write, `team_id` team.manage |
| `DELETE /projects/{p}` | project.delete |
| `PUT, DELETE /projects/{p}/members/{user}` | team.manage |
| `GET /projects/{p}/env?environment=` | env.read, masked |
| `PUT /projects/{p}/env` | env.write |
| `GET, DELETE /projects/{p}/env/{name}?environment=`, `GET /projects/{p}/env-export?environment=` | env.write |
| `POST /projects/{p}/pipelines` `{branch, commit, config}` | pipeline.run, `config` pipeline.configure |
| `GET /pipelines?project=&limit=`, `GET /pipelines/{id}` | project.read |
| `POST /pipelines/{id}/cancel`, `POST /pipelines/{id}/retry` | pipeline.run |
| `GET /pipelines/{id}/logs?step=`, `GET /pipelines/{id}/logs/stream` | project.read |
| `GET /pipelines/{id}/artifacts`, `GET /pipelines/{id}/artifacts/{artifact}` | project.read |
| `POST /projects/{p}/deploy` `{image, environment, strategy, replicas, port, ...}` | deploy.create |
| `POST /projects/{p}/promote` `{from, to}` | deploy.create |
| `POST /projects/{p}/environments/{e}/scale` `{replicas}` | deploy.create |
| `POST /projects/{p}/rollback` `{environment, version}` | deploy.rollback |
| `DELETE /projects/{p}/environments/{e}` | deploy.rollback |
| `GET /deployments?project=&environment=&limit=`, `GET /deployments/{id}` | project.read |
| `GET /projects/{p}/status?environment=` | project.read |
| `GET /projects/{p}/logs?environment=&level=&since=&tail=`, `GET /projects/{p}/logs/stream` | project.read |
| `GET /activity?project=&limit=` | shows what you may see |
| `GET /alerts`, `POST /alerts/{id}/acknowledge` | shows what you may see |
| `GET /components` | project.read |
| `GET /notifications` | project.read |
| `PUT /notifications`, `POST /notifications/test` | settings.manage |

`GET /deployments` returns the newest first, 100 of them or `limit`, and always those that are active
or in progress.

The streams are server-sent events. The one of a pipeline ends with `event: end` and the final
state.

```bash
curl -H "Authorization: Bearer $NEXUSOPS_API_KEY" \
  -d '{"image": "registry.example.com/shop:1.4", "environment": "staging"}' \
  http://localhost:8080/api/v1/projects/shop/deploy
```
