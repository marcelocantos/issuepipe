# AGENTS.md

issuepipe is a Go HTTP service: GitHub issue webhooks (HMAC) into per-repo
sqlpipe Master SQLite files, plus a Bearer GitHub-token JSON export under
`/v1`. It does **not** serve sqlpipe Replica transport.

Public surface: [README.md](README.md), [STABILITY.md](STABILITY.md),
[agents-guide.md](agents-guide.md). `--help` / `--help-agent` on the binary
match those endpoints; `--version` is `issuepipe 0.6.0`.

## Release

issuepipe is a hosted service on Fly (https://issuepipe.fly.dev), not a
tool people install, so it has no Homebrew formula. A release is a tag
plus `fly deploy` from the tagged commit.

homebrew_tap: disabled

## Build and test

```bash
make build                 # CGO_ENABLED=1 → bin/issuepipe
make fmt vet test          # gofmt -l, go vet, go test ./...
make bullseye              # fmt + vet + test + clean tree
```

sqlpipe is CGO (C++23). If a parent `go.work` does not list this module,
prefix with `GOWORK=off`.

## Layout

```
cmd/issuepipe     process: env, optional backfill, mux, listen
internal/config   LISTEN_ADDR, DATA_DIR, webhook secret, PAT, API base
internal/store    Catalog of repo_<id>.db + sqlpipe Master + issues DDL
internal/webhook  HMAC + issues upsert
internal/backfill list-issues poll (single GITHUB_TOKEN)
internal/auth     GitHub /user + /user/repos (no local ACL)
internal/api      /v1 JSON export
```

Do not document a localhost sqlpipe Replica pipeline; HEAD’s read path is
`GET /v1/…` with `Authorization: Bearer` (or `X-GitHub-Token`).
