# AgentForge (ax-agent-poc)

SaaS control plane that turns prompts into isolated gVisor sandbox jobs executed by the
`ax` CLI. Go 1.27, standard library only.

## Architecture

```
client ──HTTP──> internal/web ──> internal/jobs ──> internal/axclient ──> ax CLI ──> gVisor sandbox
                      │                │                                    (omp agent, model from AX_MODEL)
                      │                └── data/jobs.json, data/artifacts/<job-id>/
                      └── internal/auth ── data/tenants.json
```

| Package | Responsibility |
| --- | --- |
| `internal/auth` | Mutex-guarded tenant store, API-key lookup, credit deduction/refund, atomic JSON persistence. |
| `internal/axclient` | `Runner` interface plus `CLIRunner`, a thin `ax apply` / `resume` / `ssh` / `delete` driver with safe tar extraction. |
| `internal/jobs` | Templates, FIFO queue, `MAX_CONCURRENT_JOBS` workers, per-job timeout, 2s `CheckDone`/`ReadLogs` polling, artifact export, guaranteed `DeleteTask`. |
| `internal/web` | API, SSE updates, sandboxed artifact preview, tar.gz download, embedded static frontend. |
| `cmd/server` | Env config, wiring, graceful shutdown. |

Job lifecycle: `queued -> running -> completed | failed`. A job's template cost is deducted
at submit time and refunded when `RunTask` fails before the sandbox starts (including queue
exhaustion and refused tasks). Artifacts are always exported before `DeleteTask`.

## Quickstart

```sh
go run ./cmd/server          # http://127.0.0.1:8090, state in ./data
```

Seeded on first run (`data/tenants.json`):

| API key | Tenant | Atespace | Credits |
| --- | --- | --- | --- |
| `af_demo_key_001` | demo | default | 10 |
| `af_pro_key_002` | acme | default | 25 |

```sh
curl -s localhost:8090/healthz
curl -s -H 'X-API-Key: af_demo_key_001' localhost:8090/api/me
curl -s -H 'X-API-Key: af_demo_key_001' localhost:8090/api/templates
curl -s -H 'X-API-Key: af_demo_key_001' -H 'content-type: application/json' \
  -d '{"templateId":"landing-page","prompt":"Landing page for a coffee roastery"}' \
  localhost:8090/api/jobs
curl -s -H 'X-API-Key: af_demo_key_001' localhost:8090/api/jobs/<id>
curl -N -H 'X-API-Key: af_demo_key_001' localhost:8090/api/jobs/<id>/events
```

The runner needs the `ax` CLI on `PATH` and a reachable gateway; the `omp` binary inside the
sandbox comes from `AX_RUNNER_IMAGE`.

## API

Authentication: `X-API-Key: <key>` header, or `?api_key=<key>` for browser contexts
(iframes, `EventSource`).

| Method + path | Purpose |
| --- | --- |
| `GET /` | Embedded frontend (`internal/web/static/`). |
| `GET /static/{path...}` | Embedded static assets. |
| `GET /healthz` | `{"ok":true}`, unauthenticated. |
| `GET /api/me` | Tenant, key, current credits, atespace, max concurrency. |
| `GET /api/templates` | Built-in job templates. |
| `GET /api/jobs` | Tenant jobs, newest first. |
| `POST /api/jobs` | `{templateId, prompt, repoUrl}`; deducts cost, returns `201` job. |
| `GET /api/jobs/{id}` | Job snapshot including `logs`. |
| `GET /api/jobs/{id}/events` | SSE `event: update` snapshots until `completed`/`failed`. |
| `GET /jobs/{id}/preview/{filepath...}` | Artifact file (default `index.html`), `Content-Security-Policy: sandbox`. |
| `GET /jobs/{id}/download` | `.tar.gz` of the job's artifacts. |

`repo-review` requires `repoUrl` to start with `https://github.com/`.

Environment variables:

| Variable | Default |
| --- | --- |
| `ADDR` | `127.0.0.1:8090` |
| `DATA_DIR` | `./data` |
| `MAX_CONCURRENT_JOBS` | `2` |
| `JOB_TIMEOUT_SEC` | `180` |
| `AX_WORKSPACE` | `omp-9router` |
| `AX_GATEWAY` | `nine-router` |
| `AX_MODEL` | `nine-router/deepseek-v4.1-flash-1017` |
| `AX_RUNNER_IMAGE` | `ghcr.io/google/ax/ax-runner@sha256:0937ebe5ad2d8db6bb25e88ded44d2d65de1b1bd8f0a9a97c6bb3787407d9947` |

## Deploy

```sh
docker build -t ghcr.io/fzzzn/ax-agent-poc:latest .
kubectl apply -f deploy/k8s.yaml
kubectl -n agentforge port-forward svc/agentforge 8090:80
```

`deploy/k8s.yaml` creates the `agentforge` namespace, a single-replica Deployment with an
`emptyDir` data volume and `/healthz` probes, and a ClusterIP Service on port 80. The image
ships `kubectl` and `tar`; add the `ax` binary (see the Dockerfile comment) and its
credentials before running real jobs. Keep `replicas: 1` unless `DATA_DIR` moves to a shared,
lock-aware store; job state is file-backed.
