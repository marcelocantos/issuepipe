# Stability

issuepipe is pre-1.0. This catalogue is the public interaction surface of
the binary that HEAD builds (`issuepipe 0.6.0` from `--version`; tag
`v0.6.0`). After 1.0, breaking changes to this surface require a major version
bump (fork, per project policy). Until then, treat **Fluid** items as
allowed to change without notice.

Snapshot as of **0.6.0**.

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
| `--version` / `-version` | Print `issuepipe 0.6.0` and exit | **Fluid** (string literal; untagged) |
| `--help` / `-help` | Print usage and exit | **Stable** |
| `--help-agent` / `-help-agent` | Print the embedded agent guide and exit | **Fluid** (prose) |

Unknown flags: Go `flag` default (stderr + exit 2).

## HTTP endpoints

| Method + path | Auth | Behaviour | Stability |
|---------------|------|-----------|-----------|
| `POST /webhook/github` | `X-Hub-Signature-256: sha256=<hex>` HMAC-SHA256 of raw body | Store GitHub `issues` (also when the event header is missing) and `issue_comment` events into `repo_<id>.db` under the write rules below; reply `{"ok":true,"changed":<bool>}` | **Stable** (`issue_comment` and `changed`: **Fluid**) |
| `POST /webhook/github` with `X-GitHub-Event: ping` | HMAC | 200 `{"ok":true,"event":"ping"}` | **Stable** |
| `POST /webhook/github` with any other event, or a comment on a pull request | HMAC | 200 `{"ok":true,"ignored":true}` (so GitHub does not retry) | **Stable** |
| `GET /health` | none | 200 body `ok` | **Stable** |
| `GET /v1/me` | Bearer | JSON `{id, login}` | **Fluid** |
| `GET /v1/repos` | Bearer | JSON `{repos: [<int64>, …]}` | **Fluid** |
| `GET /v1/repos/{id}/issues` | Bearer | JSON `{repo_id, revision, issues: […]}`; a repo with no deliveries answers an empty export without creating a database | **Fluid** |
| `GET /v1/repos/{id}` | Bearer | Same export as `…/issues` | **Fluid** (undocumented in `--help`; implemented) |

Webhook rejects: wrong method 405; body over 1 MiB 413; bad/missing HMAC 401;
unparseable `issues` or `issue_comment` payload 400; storage failure 500. Incomplete issue payloads (missing node
id or repo id) return 200 ignored.

`/v1` rejects: missing token 401; GitHub `/user` failure 401; repo id not
in the token’s GitHub-visible set **403** (not 404 — existence of an
unauthorized Master is not leaked); non-integer `{id}` 400; other `/v1`
paths 404.

## Relay and local mode (0.4.0, all **Fluid**)

| Surface | Behaviour |
|---------|-----------|
| `cmd/ingest` `POST /` | Verify `X-Hub-Signature-256`; store any event once per `X-GitHub-Delivery` in Firestore `deliveries` (gzipped body, `event`, `action`, `repo_id`, `repo`, `received_at`, `expire_at`, `truncated`); reply `{"ok":true,"stored":<bool>}`. 401 bad signature; 400 missing event or invalid delivery id; 500 store failure (GitHub then shows the delivery failed) |
| `cmd/ingest` `GET /health` | `ok` |
| `issuepipe local` | Follow Firestore from the `events.db` cursor; serve `/v1` on loopback with a local bearer token and `ISSUEPIPE_REPOS` |
| `?wait_after=<revision>` on `/v1/repos/{id}/issues` | Long-poll: answer when revision > value, else after 60 s; 400 for a negative or non-integer value |
| `events.db` | `events` table, UNIQUE `delivery_id`, ordered by `received_ns` |
| `POST /v1/connect` (0.5.0) | `{"repo":"owner/name"}` → `{repo_id, repo, revision, hook, duplicates_removed}`; 400 bad name, 404 not found or not visible, 403 no admin, 502 other GitHub or backfill failure |
| `issuepipe connect owner/name` (0.5.0) | Calls the running daemon's `/v1/connect` |
| `author_association` (0.5.0) | On every exported issue and comment; GitHub's value, empty for rows stored before 0.5.0 until they next change |

## `/v1` authentication

| Item | Value | Stability |
|------|-------|-----------|
| Header | `Authorization: Bearer <token>` (also `bearer `) | **Stable** |
| Alternate header | none (`X-GitHub-Token` removed: nothing used it) | — |
| Token kind | GitHub user access token (PAT or App user-to-server if GitHub accepts it) | **Fluid** |
| Identity | `GET {GITHUB_API}/user` | **Stable** |
| Repo scope | `GET {GITHUB_API}/user/repos` numeric `id`s | **Stable** |
| Cache | In-process, keyed by SHA-256 of the token, default TTL 60s; a rejected token is remembered 60s; malformed tokens never reach GitHub; concurrent lookups of one token or probe share one GitHub call; each lookup bounded to 30 s overall | **Fluid** |
| Admission | At most 8 GitHub lookups at once, 2 per token; rejected tokens budgeted at 10 a minute per client address (`Fly-Client-IP` via Fly's proxy, IPv6 by /64) and 60 overall. A token that has read a repository this Master holds is trusted: 4 further slots, no budgets, remembered by SHA-256 for 30 days in `$DATA_DIR/auth-trusted.json`. Refusals are 503 `Retry-After: 2` naming the cause | **Fluid** |
| Status | 401 only when GitHub rejects the token or it cannot be one; GitHub failing is 502, slow or busy is 503 `Retry-After` | **Fluid** |
| Repo access | In `/user/repos` **and** `GET /repositories/{id}/issues` succeeds with the caller's token (cached per token and repo) | **Fluid** |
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
| `rev` | number: repository revision at which the issue or one of its comments last changed; `0` for rows untouched since v0.2.0 | **Fluid** |
| `deleted` | bool: tombstone of a deleted or transferred-away issue (body emptied) | **Fluid** |
| `comments` | array of comment objects, oldest first, tombstones included | **Fluid** |

Top level also carries `revision` (number), which rises by one each time
stored content in the repository changes. **Fluid.**

Comment object: `comment_node_id`, `comment_id`, `author_login`, `body`,
`html_url`, `created_at`, `updated_at`, `deleted`, `rev`. **Fluid.**

Write rules (**Fluid**): identity is the node id; an older `updated_at`
never overwrites a newer row; deletes and transfers leave tombstones that
no later delivery revives; `revision` and `rev` move only when exported
content changes, so redelivery is a no-op; deliveries for one repository
are applied one at a time.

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
`RunForDiscovered` (issues, then comments) runs with a 5-minute timeout after the listener binds.
**Fluid** (order is current behaviour, not a contract).

## On-disk Masters

| Item | Value | Stability |
|------|-------|-----------|
| Path | `{DATA_DIR}/repo_<id>.db` | **Stable** |
| Engine | sqlpipe Go `Database` + in-process `Master` | **Stable** |
| Issues DDL | `CREATE TABLE IF NOT EXISTS issues` (INTEGER PK `id`; UNIQUE `issue_node_id`); missing `rev` and `deleted_at` columns are added on open | **Fluid** |
| Columns | `id`, `issue_node_id`, `repo_id`, `repo_node_id`, `number`, `title`, `body`, `state`, `labels_json`, `author_login`, `html_url`, `updated_at`, `raw_json`, `rev`, `deleted_at` | **Fluid** |
| Other tables | `comments` (UNIQUE `comment_node_id`), `repo_meta` (one row: `revision`) | **Fluid** |
| Writes | One transaction per delivery under a per-repository lock, then `Master.Flush` | **Stable** |

sqlift auto-migrate is **not** used on open (sqlpipe meta tables would look
undesired). Additive column changes do not rewrite existing files.

## Signals

SIGINT / SIGTERM: 10s `Shutdown`. **Stable.**
