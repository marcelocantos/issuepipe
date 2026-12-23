# issuepipe

GitHub webhook relay to a laptop. Every GitHub event reaches a local store,
including events sent while the laptop was asleep or offline, with nothing
of ours running between events.

```
GitHub webhooks ──► ingest (Cloud Run, scales to zero) ──► Firestore
                                                              │  realtime listener,
                                                              ▼  resumes from a cursor
                    issuepipe local (laptop LaunchAgent) ──► event log + issue store
                                                              │
                          Bullseye etc. ◄── GET /v1 on 127.0.0.1 (long-poll)
```

`--version` prints `issuepipe 0.6.0`. Third-party licences: [NOTICE](NOTICE).

## Relay

- **Ingest** (`cmd/ingest`, Cloud Run service `issuepipe-ingest` in GCP
  project `marcelocantos-com`, `australia-southeast1`). It verifies
  `X-Hub-Signature-256`, then stores **any** event type in Firestore
  database `issuepipe`, collection `deliveries`, as one document per
  `X-GitHub-Delivery`. A GitHub redelivery is a no-op. Payloads are gzipped.
  A payload too large for one document is trimmed rather than refused: a
  `push` loses its `commits` array, and any other event keeps only its
  identifying fields. The stored body then carries an
  `issuepipe_truncated` object. Documents expire after 7 days (Firestore
  TTL on `expire_at`). Deploy with `make deploy-ingest`. The webhook secret
  is Secret Manager `issuepipe-webhook-secret`.
- **`issuepipe local`** (laptop). It catches up from its cursor in pages,
  then holds a Firestore realtime listener, so a delivery arrives within
  about a second while online. After any outage it resumes from the cursor,
  re-reading a 5-minute overlap that the event log de-duplicates.
  - Every delivery goes into the event log (`events.db`).
  - `issues` and `issue_comment` are also applied to the per-repo issue
    store under the [write rules](#write-rules).
  - It serves `/v1` on loopback.
  - It authenticates to Google with Application Default Credentials.

| Variable (`issuepipe local`) | Default | Meaning |
|---|---|---|
| `ISSUEPIPE_GCP_PROJECT` | — (required) | GCP project holding Firestore |
| `ISSUEPIPE_FIRESTORE_DB` | `issuepipe` | Firestore database |
| `ISSUEPIPE_HOME` | `~/.local/share/issuepipe` | `events.db` and `repos/repo_<id>.db` |
| `ISSUEPIPE_LISTEN` | `127.0.0.1:18761` | loopback only |
| `ISSUEPIPE_TOKEN_FILE` | `~/.config/issuepipe/local-token` | bearer token for `/v1`; created 0600 on first run, refused if group/world readable |
| `ISSUEPIPE_REPOS` | none | comma-separated repository ids `/v1` may serve, in addition to connected ones |
| `ISSUEPIPE_INGEST_URL` | none | ingest URL; enables connect |
| `ISSUEPIPE_REPOS_FILE` | `~/.config/issuepipe/repos.json` | connected repositories |
| `ISSUEPIPE_SECRET_NAME` | `issuepipe-webhook-secret` | Secret Manager secret for hooks |
| `ISSUEPIPE_GH_TOKEN_CMD` | `gh auth token` | prints a GitHub token with admin on connected repos |

### Connecting a repository

`issuepipe connect owner/name` (or `POST /v1/connect {"repo":"owner/name"}`
with the local token) links a repository in one idempotent step:

- It ensures exactly one webhook delivering every event to the ingest, with
  the Secret Manager secret. It creates one, or refreshes and repoints an
  existing relay or legacy Fly hook, and removes duplicates.
- It adds the repository to the readable set, persisted in
  `~/.config/issuepipe/repos.json`, with no restart needed.
- It backfills the repository's existing issues and comments, since the relay
  only carries events from then on.

It returns `{repo_id, repo, revision, hook, duplicates_removed}`. It needs
`ISSUEPIPE_INGEST_URL` set and a GitHub token with admin on the repository
(`ISSUEPIPE_GH_TOKEN_CMD`, default `gh auth token`). A repository you cannot
administer gets 403 and nothing changes. Bullseye calls it for every ledger
whose remote is on GitHub.

Every issue and comment in the export carries `author_association`
(`OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`,
`NONE`, ...), so consumers can treat reports from outsiders as untrusted.

In local mode `/v1` takes `Authorization: Bearer <token from the file>`
instead of a GitHub token, lists exactly the configured repositories, and
serves a configured repository before its first delivery (an empty export at
revision 0). Unconfigured ids get 403.

`GET /v1/repos/{id}/issues?wait_after=<revision>` (both modes) long-polls.
It answers with the normal export as soon as the repository's revision
exceeds `<revision>`, or after 60 seconds either way.

The Fly deployment described below (`issuepipe` with no arguments) is the
previous design for webhooks. Its webhook role was retired on 2026-12-06:
every repository's hook points at the ingest, and none at Fly. The machine
was started again on 2026-12-23 for Tesla Fleet Telemetry
([docs/tesla.md](docs/tesla.md)), on a dedicated IPv4; its webhook endpoint
still answers but no hook uses it.

## What it serves

| Path | Auth | Role |
|------|------|------|
| `POST /webhook/github` | `X-Hub-Signature-256` (`sha256=<hex>`) | store `issues` and `issue_comment` events (see [Write rules](#write-rules)); `ping`, other events and pull request comments return 200 without write |
| `GET /health` | none | liveness (`ok`) |
| `GET /v1/me` | `Authorization: Bearer` | `{id, login}` from GitHub `GET /user` |
| `GET /v1/repos` | same | `{repos: [<id>, …]}` — intersection of on-disk Masters and token-accessible GitHub repos |
| `GET /v1/repos/{id}/issues` | same | `{repo_id, revision, issues: […]}` if the token may access that repo; **403** if not (no 404 leak). A repo with no deliveries yet answers an empty export and is not created. Bare `GET /v1/repos/{id}` also exports |

Unauthorized `/v1` calls without a token, or with a token GitHub rejects, are **401**. A failing GitHub is **502** and a slow or busy one **503** with `Retry-After`: retry those, keep the token.

### Export

`raw_json` is stored on disk and never returned.

- `revision` rises by one each time stored content in the repository changes.
  Redelivering identical content does not move it.
- Each issue: `issue_node_id`, `repo_id`, `repo_node_id`, `number`, `title`,
  `body`, `state`, `labels_json`, `author_login`, `html_url`, `updated_at`,
  `rev`, `deleted`, `comments`. `rev` is the revision at which the issue or
  one of its comments last changed.
- Each comment, oldest first: `comment_node_id`, `comment_id` (GitHub's
  numeric id, as in `#issuecomment-<id>`), `author_login`, `body`,
  `html_url`, `created_at`, `updated_at`, `deleted`, `rev`.
- Rows written by v0.2.0 export `rev: 0` until they next change.

### Write rules

- Identity is the GitHub node id: `issue_node_id` for issues,
  `comment_node_id` for comments. A comment belongs to the issue whose
  `issue_node_id` it carries.
- A delivery older than the stored row (by `updated_at`) is ignored, so a
  late or redelivered event never overwrites a newer one.
- A deleted issue, an issue transferred to another repository, and a
  deleted comment become tombstones: `deleted: true`, body emptied. A
  deleted issue's comments are emptied too. No later delivery revives a
  tombstone.
- Deliveries for one repository are applied one at a time.
- Boot backfill (with `GITHUB_TOKEN`) lists issues and comments, which
  recovers what arrived while the process was down. It does not detect
  deletions.

## Tesla Fleet Telemetry

issuepipe also receives the owner's cars' Fleet Telemetry over mutual TLS
on its own raw TCP port and keeps each field's latest value in `car.db`,
a sqlpipe Master that one authenticated replica follows over
`POST /v1/pipe/car`. It serves the Fleet API app's public key at
`/.well-known/appspecific/com.tesla.3p.public-key.pem`. See
[docs/tesla.md](docs/tesla.md).

## Quick start

```bash
export GITHUB_WEBHOOK_SECRET=dev-secret
export DATA_DIR=./data
export BACKFILL_ON_START=false
make build && ./bin/issuepipe
```

Flags: `--version`, `--help`, `--help-agent` (also see [agents-guide.md](agents-guide.md)).

When `BACKFILL_ON_START` is true and `GITHUB_TOKEN` is set, a list-issues
and list-comments poll runs after the HTTP server binds (up to five minutes).

## Environment

| Variable | Required | Default | Meaning |
|----------|----------|---------|---------|
| `GITHUB_WEBHOOK_SECRET` | yes | — | HMAC secret for `X-Hub-Signature-256` |
| `DATA_DIR` | no | `/data` | Per-repo `repo_<id>.db` directory |
| `LISTEN_ADDR` | no | `:8080` | HTTP bind |
| `GITHUB_TOKEN` | no | — | Single PAT for cold-start backfill (not used for `/v1` auth) |
| `GITHUB_API` | no | `https://api.github.com` | API base |
| `BACKFILL_ON_START` | no | `true` | Run list-issues and list-comments poll on boot |

`/v1` authorization is delegated to GitHub (`GET /user`, `GET /user/repos`)
with a ~60s in-process cache. There is no local ACL. Backfill is still one
optional PAT for every discovered repo, not App installation tokens.

## License

Apache-2.0
