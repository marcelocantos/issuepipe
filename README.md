# issuepipe

Fly-hosted GitHub-issue ingest: HMAC webhooks for issues and their comments (and optional PAT backfill)
write per-repo SQLite files that each wrap an in-process **sqlpipe Master**.
Clients read those tables over **HTTP JSON**, not over sqlpipe’s Replica
protocol.

`--version` prints `issuepipe 0.3.0`. Third-party licences: [NOTICE](NOTICE).

```
Repo webhooks → issuepipe (Fly) → GET /v1 JSON (Bearer GitHub token)
```

Live: https://issuepipe.fly.dev — `/health`, HMAC webhooks, and `/v1` export.

sqlpipe `Master` is constructed per `DATA_DIR/repo_<id>.db` and `Flush`ed
after each upsert so a future Replica transport could attach. **This process
does not serve `HandleMessage` or any sqlpipe transport.** 🎯T32 is the
Bearer-scoped JSON export, not a GitHub App.

## What it serves

| Path | Auth | Role |
|------|------|------|
| `POST /webhook/github` | `X-Hub-Signature-256` (`sha256=<hex>`) | store `issues` and `issue_comment` events (see [Write rules](#write-rules)); `ping`, other events and pull request comments return 200 without write |
| `GET /health` | none | liveness (`ok`) |
| `GET /v1/me` | `Authorization: Bearer` or `X-GitHub-Token` | `{id, login}` from GitHub `GET /user` |
| `GET /v1/repos` | same | `{repos: [<id>, …]}` — intersection of on-disk Masters and token-accessible GitHub repos |
| `GET /v1/repos/{id}/issues` | same | `{repo_id, revision, issues: […]}` if the token may access that repo; **403** if not (no 404 leak). A repo with no deliveries yet answers an empty export and is not created. Bare `GET /v1/repos/{id}` also exports |

Unauthorized `/v1` calls without a token, or with a token GitHub rejects, are **401**.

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
