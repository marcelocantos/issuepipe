# issuepipe

Fly-hosted **sqlpipe Master** that ingests GitHub **issue webhooks** into
per-repo SQLite tables.

This is Stage 1 of the bullseye GitHub-issues integration (🎯T31):

```
Repo webhooks → issuepipe (Fly Master) → sqlpipe Replicas (localhost)
```

**Transport decision (2026-07-18):** Stage 1 uses **repo webhooks** (agent can
register them via `gh`). A GitHub App is deferred until bullseye 🎯T32
(user auth / installation tokens). Same `POST /webhook/github` + HMAC
either way.

Per-repo table/DB partitioning is intentional: later auth (🎯T32) scopes each
Replica to the connecting user's GitHub-readable repos at ownership
granularity inside the convergence boundary.

## Status

Live: https://issuepipe.fly.dev — health + HMAC-verified webhooks and the
authorized `/v1` Replica export. The binary reports `issuepipe 0.2.0`
(`issuepipe --version`); the repository carries no git tags and no release
workflow. Tests cover signature reject, idempotent upserts, per-repo Masters,
authorized/forbidden export, and cold-start backfill.

## Quick start

```bash
export GITHUB_WEBHOOK_SECRET=dev-secret
export DATA_DIR=./data
export BACKFILL_ON_START=false
make build && ./bin/issuepipe
```

`CGO_ENABLED=1` is required (sqlpipe is a cgo binding); `make build` sets it.

Webhook endpoint: `POST /webhook/github` with `X-Hub-Signature-256` and
`X-GitHub-Event: issues`. Request bodies are capped at 1 MiB; larger ones are
rejected with 413. A `ping` event is answered without a store write, and any
other event type is accepted and ignored with 200 so GitHub does not retry.

## Command line

```
issuepipe                 Start the HTTP server
issuepipe --version       Print the version and exit
issuepipe --help          Print usage, environment and endpoints
issuepipe --help-agent    Print the embedded agent guide
```

## Endpoints

| Method + path | Auth | Purpose |
|---|---|---|
| `POST /webhook/github` | HMAC `X-Hub-Signature-256` | Ingest issue events |
| `GET /health` | none | Liveness (`ok`) |
| `GET /v1/me` | GitHub user token | `{id, login}` for the token |
| `GET /v1/repos` | GitHub user token | Master repo ids the token may read |
| `GET /v1/repos/{id}/issues` | GitHub user token | Full issue export for one repo |
| `GET /v1/repos/{id}` | GitHub user token | Alias for the export above |

`/v1` requests take the token from `Authorization: Bearer <token>` or from an
`X-GitHub-Token` header. Authorization is delegated to GitHub — `GET /user`
plus a paginated `GET /user/repos`, cached for 60s per token — so there are no
local ACLs. Repos the token cannot read are omitted from `/v1/repos` and return
403 (never 404) from the export, so their existence is not leaked.

## Environment

| Variable | Required | Default | Meaning |
|----------|----------|---------|---------|
| `GITHUB_WEBHOOK_SECRET` | yes | — | HMAC secret |
| `DATA_DIR` | no | `/data` | Per-repo `repo_<id>.db` directory |
| `LISTEN_ADDR` | no | `:8080` | HTTP bind |
| `GITHUB_TOKEN` | no | — | Token for cold-start backfill |
| `GITHUB_API` | no | `https://api.github.com` | API base |
| `BACKFILL_ON_START` | no | `true` | Run list-issues poll on boot |

The boot backfill runs only when `BACKFILL_ON_START` is true **and**
`GITHUB_TOKEN` is non-empty. It runs synchronously before the listener starts,
under a 5-minute timeout, so `/health` does not answer while it is in progress.

## Development

```bash
GOWORK=off make test      # go test ./...
GOWORK=off make fmt vet
GOWORK=off make bullseye  # fmt + vet + test + clean-tree assertion
make build
```

`GOWORK=off` is needed when the checkout lives under
`~/work/github.com/marcelocantos/`, whose parent `go.work` does not list this
module; without it `go test ./...` fails to resolve `./...`. Architecture,
layout, and conventions: [CLAUDE.md](CLAUDE.md).

## License

Apache-2.0
