# issuepipe

Fly-hosted sqlpipe Master (Go) that ingests GitHub issue webhooks into per-repo
SQLite databases and serves an authorized read API to Replicas.

## Build, test, run

All commands run from the repo root. **`GOWORK=off` is required** when the
checkout sits under `~/work/github.com/marcelocantos/`: that directory has a
parent `go.work` which this module is not listed in, and `go test ./...` fails
with `pattern ./...: directory prefix . does not contain modules listed in
go.work`. A git worktree outside that tree needs no override.

```bash
GOWORK=off make test     # go test ./...
GOWORK=off make fmt      # gofmt -l . ; fails if any file is unformatted
GOWORK=off make vet      # go vet ./...
GOWORK=off make bullseye # fmt + vet + test, then assert a clean git tree
make build               # CGO_ENABLED=1 -> bin/issuepipe
```

`CGO_ENABLED=1` is mandatory: sqlpipe is a cgo binding over a C++23 library.

Run locally:

```bash
export GITHUB_WEBHOOK_SECRET=dev-secret
export DATA_DIR=./data
export BACKFILL_ON_START=false
make build && ./bin/issuepipe
```

There is no CI workflow and no release tagging; the version string is a
constant in `cmd/issuepipe/main.go`.

## CLI surface

`cmd/issuepipe/main.go` parses exactly three flags, all of which print and
exit; with none of them the process starts the HTTP server.

| Flag | Effect |
|------|--------|
| `--version` | Print `issuepipe <version>` |
| `--help` | Print usage, environment table and endpoint list |
| `--help-agent` | Print the embedded agent guide (`agentGuide` in `main.go`) |

## HTTP surface

| Method + path | Auth | Notes |
|---|---|---|
| `POST /webhook/github` | HMAC `X-Hub-Signature-256` | Body capped at 1 MiB; over-size -> 413 |
| `GET /health` | none | Returns `ok` |
| `GET /v1/me` | GitHub user token | `{id, login}` |
| `GET /v1/repos` | GitHub user token | Master repo ids the token can access |
| `GET /v1/repos/{id}/issues` | GitHub user token | Full issue export |
| `GET /v1/repos/{id}` | GitHub user token | Undocumented alias for the export above |

`/v1/me/` and `/v1/repos/` (trailing slash) are accepted too. The token is read
from `Authorization: Bearer <token>` or, as a fallback for simple clients, from
an `X-GitHub-Token` header (`internal/auth/github.go` `BearerToken`).

Authorization has no local ACLs: `internal/auth` calls `GET /user` and
paginates `GET /user/repos` (affiliation `owner,collaborator,organization_member`)
and caches the resulting repo-id set per token for 60s. An unauthorized repo id
always yields 403, never 404, so existence is not leaked.

Webhook handling: signature is verified before anything else; `ping` returns
`{"ok":true,"event":"ping"}`; any `X-GitHub-Event` other than `issues` is
accepted and ignored with 200 so GitHub does not retry.

## Layout

| Path | Role |
|---|---|
| `cmd/issuepipe` | Flag parsing, config load, backfill, mux, graceful shutdown |
| `internal/config` | `FromEnv`; `GITHUB_WEBHOOK_SECRET` is the only required var |
| `internal/webhook` | HMAC verify (`hmac.go`), payload parse (`parse.go`), upsert handler |
| `internal/store` | `Catalog` of one SQLite file + sqlpipe Master per repo id, `IssuesDDL` |
| `internal/auth` | GitHub identity and repo-access resolution with a TTL cache |
| `internal/api` | `/v1/*` authorized export |
| `internal/backfill` | Cold-start `GET /repositories/{id}/issues` poll |
| `docs/audits` | Point-in-time audit reports |

Data files are `"$DATA_DIR"/repo_<repoID>.db`, one per GitHub repository
numeric id. Partitioning is deliberate: it lets authorization gate convergence
at DB-ownership granularity.

## Conventions

- Every source file carries the Apache-2.0 SPDX header pair.
- Issue identity is the GitHub node id (`issue_node_id UNIQUE`), never
  owner/name strings; upserts are therefore idempotent under redelivery.
- Replicated tables need an `INTEGER PRIMARY KEY` rowid alias for sqlpipe, so
  `issues` carries a synthetic `id` alongside the node id.
- Schema is created with `CREATE TABLE IF NOT EXISTS`, not sqlift migrate, so
  reopening a Master does not try to migrate away sqlpipe's `_sqlpipe_meta`
  tables.

## Deployment

`fly.toml` deploys `Dockerfile` to the `issuepipe` Fly app in `syd`, with a
`issuepipe_data` volume mounted at `/data`, an HTTP health check on `/health`
every 15s, and `auto_stop_machines = "off"` so webhooks are never dropped to a
cold start. Build and runtime share an `ubuntu:24.04` base so the cgo binary's
glibc and `libstdc++6` match.

Note that boot backfill runs synchronously before `ListenAndServe`
(`cmd/issuepipe/main.go`), under a 5-minute timeout, and only when both
`BACKFILL_ON_START` is true and `GITHUB_TOKEN` is non-empty. While it runs
`/health` does not answer.
