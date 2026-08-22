# issuepipe

Fly-hosted GitHub-issue ingest: HMAC webhooks (and optional PAT backfill)
write per-repo SQLite files that each wrap an in-process **sqlpipe Master**.
Clients read those tables over **HTTP JSON**, not over sqlpipe’s Replica
protocol.

`--version` prints `issuepipe 0.2.0` (no git tags).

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
| `POST /webhook/github` | `X-Hub-Signature-256` (`sha256=<hex>`) | upsert `issues` events; `ping` and other events return 200 without write |
| `GET /health` | none | liveness (`ok`) |
| `GET /v1/me` | `Authorization: Bearer` or `X-GitHub-Token` | `{id, login}` from GitHub `GET /user` |
| `GET /v1/repos` | same | `{repos: [<id>, …]}` — intersection of on-disk Masters and token-accessible GitHub repos |
| `GET /v1/repos/{id}/issues` | same | `{repo_id, issues: […]}` if the token may access that repo; **403** if not (no 404 leak). Bare `GET /v1/repos/{id}` also exports |

Unauthorized `/v1` calls without a token, or with a token GitHub rejects, are **401**.

Export issue objects omit `raw_json` (stored on disk, not returned):

`issue_node_id`, `repo_id`, `repo_node_id`, `number`, `title`, `body`, `state`, `labels_json`, `author_login`, `html_url`, `updated_at`.

## Quick start

```bash
export GITHUB_WEBHOOK_SECRET=dev-secret
export DATA_DIR=./data
export BACKFILL_ON_START=false
make build && ./bin/issuepipe
```

Flags: `--version`, `--help`, `--help-agent` (also see [agents-guide.md](agents-guide.md)).

When `BACKFILL_ON_START` is true and `GITHUB_TOKEN` is set, a list-issues
poll runs **before** the HTTP server binds (up to five minutes).

## Environment

| Variable | Required | Default | Meaning |
|----------|----------|---------|---------|
| `GITHUB_WEBHOOK_SECRET` | yes | — | HMAC secret for `X-Hub-Signature-256` |
| `DATA_DIR` | no | `/data` | Per-repo `repo_<id>.db` directory |
| `LISTEN_ADDR` | no | `:8080` | HTTP bind |
| `GITHUB_TOKEN` | no | — | Single PAT for cold-start backfill (not used for `/v1` auth) |
| `GITHUB_API` | no | `https://api.github.com` | API base |
| `BACKFILL_ON_START` | no | `true` | Run list-issues poll on boot |

`/v1` authorization is delegated to GitHub (`GET /user`, `GET /user/repos`)
with a ~60s in-process cache. There is no local ACL. Backfill is still one
optional PAT for every discovered repo, not App installation tokens.

## License

Apache-2.0
