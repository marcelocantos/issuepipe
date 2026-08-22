# Stability

issuepipe is pre-1.0. This catalogue is the public interaction surface of
the binary that HEAD builds (`issuepipe 0.2.0` from `--version`; no git
tags). After 1.0, breaking changes to this surface require a major version
bump (fork, per project policy). Until then, treat **Fluid** items as
allowed to change without notice.

Snapshot as of **0.2.0**.

## Not served

These exist in sqlpipe or in older README text and are **not** an
issuepipe API today:

| Item | Status |
|------|--------|
| sqlpipe Replica `HandleMessage` / `Flush` → `[]OutMessage` over HTTP, TCP, or any transport package | **Absent.** Masters are in-process only (`NewMaster` + `Flush` on write). |
| GitHub App / installation-token backfill | **Absent.** Optional `GITHUB_TOKEN` is one PAT for every discovered repo. |
| Local ACL, API keys, or session cookies for `/v1` | **Absent.** GitHub user token only. |

## CLI

| Flag | Behaviour | Stability |
|------|-----------|-----------|
| *(no flags)* | Start the HTTP server | **Stable** |
| `--version` / `-version` | Print `issuepipe 0.2.0` and exit | **Fluid** (string literal; untagged) |
| `--help` / `-help` | Print usage and exit | **Stable** |
| `--help-agent` / `-help-agent` | Print the embedded agent guide and exit | **Fluid** (prose) |

Unknown flags: Go `flag` default (stderr + exit 2).

## HTTP endpoints

| Method + path | Auth | Behaviour | Stability |
|---------------|------|-----------|-----------|
| `POST /webhook/github` | `X-Hub-Signature-256: sha256=<hex>` HMAC-SHA256 of raw body | Upsert GitHub `issues` events into `repo_<id>.db` | **Stable** |
| `POST /webhook/github` with `X-GitHub-Event: ping` | HMAC | 200 `{"ok":true,"event":"ping"}` | **Stable** |
| `POST /webhook/github` with any other non-empty, non-`issues` event | HMAC | 200 `{"ok":true,"ignored":true}` (so GitHub does not retry) | **Stable** |
| `GET /health` | none | 200 body `ok` | **Stable** |
| `GET /v1/me` | Bearer | JSON `{id, login}` | **Fluid** |
| `GET /v1/repos` | Bearer | JSON `{repos: [<int64>, …]}` | **Fluid** |
| `GET /v1/repos/{id}/issues` | Bearer | JSON `{repo_id, issues: […]}` | **Fluid** |
| `GET /v1/repos/{id}` | Bearer | Same export as `…/issues` | **Fluid** (undocumented in `--help`; implemented) |

Webhook rejects: wrong method 405; body over 1 MiB 413; bad/missing HMAC 401;
unparseable `issues` payload 400. Incomplete issue payloads (missing node
id or repo id) return 200 ignored.

`/v1` rejects: missing token 401; GitHub `/user` failure 401; repo id not
in the token’s GitHub-visible set **403** (not 404 — existence of an
unauthorized Master is not leaked); non-integer `{id}` 400; other `/v1`
paths 404.

## `/v1` authentication

| Item | Value | Stability |
|------|-------|-----------|
| Header | `Authorization: Bearer <token>` (also `bearer `) | **Stable** |
| Alternate header | `X-GitHub-Token: <token>` | **Fluid** |
| Token kind | GitHub user access token (PAT or App user-to-server if GitHub accepts it) | **Fluid** |
| Identity | `GET {GITHUB_API}/user` | **Stable** |
| Repo scope | `GET {GITHUB_API}/user/repos` numeric `id`s | **Stable** |
| Cache | In-process, keyed by raw token, default TTL 60s | **Fluid** |
| Local ACL | none | **Stable** (there isn’t one) |

## Export issue object (`/v1/repos/{id}/issues`)

`Content-Type: application/json`. Fields are the export DTO, **not** the
on-disk row (`raw_json` is stored and omitted here).

| Field | JSON type | Stability |
|-------|-----------|-----------|
| `issue_node_id` | string | **Fluid** |
| `repo_id` | number | **Fluid** |
| `repo_node_id` | string | **Fluid** |
| `number` | number | **Fluid** |
| `title` | string | **Fluid** |
| `body` | string | **Fluid** |
| `state` | string | **Fluid** |
| `labels_json` | string (JSON array text) | **Fluid** |
| `author_login` | string | **Fluid** |
| `html_url` | string | **Fluid** |
| `updated_at` | string | **Fluid** |

`GET /v1/me` body: `{id: number, login: string}`. **Fluid.**

`GET /v1/repos` body: `{repos: number[]}`. Empty list is `[]`, not `null`. **Fluid.**

## Environment

| Variable | Required | Default | Stability |
|----------|----------|---------|-----------|
| `GITHUB_WEBHOOK_SECRET` | yes (process exits if empty) | — | **Stable** |
| `DATA_DIR` | no | `/data` | **Stable** |
| `LISTEN_ADDR` | no | `:8080` | **Stable** |
| `GITHUB_TOKEN` | no | unset | **Fluid** (backfill only) |
| `GITHUB_API` | no | `https://api.github.com` | **Stable** |
| `BACKFILL_ON_START` | no | `true` (`strconv.ParseBool`) | **Stable** |

Boot: if `BACKFILL_ON_START` is true **and** `GITHUB_TOKEN` is non-empty,
`RunForDiscovered` runs with a 5-minute timeout **before** `ListenAndServe`.
**Fluid** (order is current behaviour, not a contract).

## On-disk Masters

| Item | Value | Stability |
|------|-------|-----------|
| Path | `{DATA_DIR}/repo_<id>.db` | **Stable** |
| Engine | sqlpipe Go `Database` + in-process `Master` | **Stable** |
| Issues DDL | `CREATE TABLE IF NOT EXISTS issues` (INTEGER PK `id`; UNIQUE `issue_node_id`) | **Fluid** (no migrate path) |
| Columns | `id`, `issue_node_id`, `repo_id`, `repo_node_id`, `number`, `title`, `body`, `state`, `labels_json`, `author_login`, `html_url`, `updated_at`, `raw_json` | **Fluid** |
| Upsert | `ON CONFLICT(issue_node_id) DO UPDATE` then `Master.Flush` | **Stable** |

sqlift auto-migrate is **not** used on open (sqlpipe meta tables would look
undesired). Additive column changes do not rewrite existing files.

## Signals

SIGINT / SIGTERM: 10s `Shutdown`. **Stable.**
