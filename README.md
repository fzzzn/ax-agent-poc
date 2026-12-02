# AgentForge

Production-ready multi-user SaaS control plane that turns AX gVisor sandboxes (`kube-cluster-era`, `omp` v19.4.1, 9Router) into a metered, iterative agent product.

## Architecture

- **Database (`internal/db`)**: SQLite (WAL mode, pure-Go `modernc.org/sqlite`) by default at `<DATA_DIR>/agentforge.db`, or PostgreSQL via `DATABASE_URL=postgres://...`, with versioned SQL migrations.
- **Auth & Credits (`internal/auth`)**:
  - Email + password (`bcrypt` cost 12) and optional GitHub OAuth (`GITHUB_CLIENT_ID` / `GITHUB_CLIENT_SECRET`).
  - `HttpOnly` `SameSite=Lax` cookie sessions (`af_session`, SHA-256 hashed in DB).
  - User-managed API keys (`af_live_...`, SHA-256 hashed in DB) for `Authorization: Bearer` / `X-API-Key`.
  - ACID credit deductions, refunds (including crash recovery on startup), and an auditable `credit_ledger`.
- **Flexible Artifact Storage (`internal/storage`)**:
  - `STORAGE_BACKEND=volume` (default): local directory / Kubernetes PVC (`<DATA_DIR>/artifacts/`).
  - `STORAGE_BACKEND=s3`: AWS S3, RustFS, or MinIO (`S3_BUCKET`, `S3_ENDPOINT`, `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY`).
- **Iterative Runs & Hardening (`internal/jobs`, `internal/web`)**:
  - Inline file editor (`GET`/`PUT /api/jobs/{id}/files/...`) + live sandboxed preview (`sandbox allow-scripts`, `Cache-Control: no-store`).
  - AI follow-up runs (`parentJobId`) that seed the next sandbox `/workspace` with the parent job's exported/edited files.
  - CSRF `Origin`/`Sec-Fetch-Site` protection, per-IP rate limiting, security headers, structured `slog` logs, `/healthz`, and `/readyz`.

## Quick Start

```bash
cp .env.example .env
go build -o bin/agentforge ./cmd/server
./bin/agentforge
```

Open `http://127.0.0.1:8090`, create an account (receives `SIGNUP_CREDITS=10`), and start running jobs.

## Docker Compose (PostgreSQL + optional MinIO S3)

```bash
docker compose up --build            # PostgreSQL + volume storage
docker compose --profile s3 up       # + MinIO for local S3 testing
```

## Verify

```bash
go test -race -v ./...
```
