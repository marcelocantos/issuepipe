# issuepipe agent guide

issuepipe is the Fly Master for GitHub issues (🎯T31–T32): webhooks fill
per-repo sqlpipe Masters on disk; **clients read over HTTP JSON**. sqlpipe
Replica `HandleMessage` is not mounted. Authorization is a GitHub user
access token (PAT or App user-to-server if GitHub accepts it) via
`GET /user` and `GET /user/repos` — no local ACLs.

Binary: `issuepipe 0.2.0` (`--version`). Live: https://issuepipe.fly.dev

## HTTP surface

Unauthenticated:

- `GET /health` → `ok`
- `POST /webhook/github` — `X-Hub-Signature-256: sha256=<hex>` HMAC of the
  raw body with `GITHUB_WEBHOOK_SECRET`. `X-GitHub-Event: issues` upserts;
  `ping` and other events return 200 without write.

Bearer GitHub token required (`Authorization: Bearer …` or `X-GitHub-Token`):

- `GET /v1/me` — `{id, login}`
- `GET /v1/repos` — `{repos: [<id>, …]}` intersection of Masters on disk
  (and currently open) with token-accessible GitHub repos
- `GET /v1/repos/{id}/issues` — `{repo_id, issues: […]}`; 403 if the token
  may not access that repo (no 404 leak of unauthorized Masters)

Missing/invalid token → 401. This JSON export is the documented converge
*equivalent* for issue tables, not sqlpipe’s replica wire.

Issue objects: `issue_node_id`, `repo_id`, `repo_node_id`, `number`,
`title`, `body`, `state`, `labels_json`, `author_login`, `html_url`,
`updated_at`. Disk also stores `raw_json`; export does not return it.

## Layout

- `cmd/issuepipe` — process entry
- `internal/webhook` — HMAC verify + upsert
- `internal/store` — per-repo SQLite + sqlpipe Master
- `internal/auth` — GitHub identity + repo scope
- `internal/api` — authorized export
- `internal/backfill` — cold-start list-issues poll (`GITHUB_TOKEN` PAT)
