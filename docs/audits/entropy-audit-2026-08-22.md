# Entropy audit — issuepipe (2026-08-22)

## Executive summary

- **Snapshot:** `/Users/marcelo/work/github.com/marcelocantos/issuepipe`
  - Branch: `master` (tracks `origin/master`)
  - HEAD: `35a53e9b243fde21d79bd86c41a718f5758e1bb0` (`35a53e9 T32: authorized Replica export API with GitHub identity scope`)
  - Initial dirty state: **clean** (`git status --porcelain=v1 -b` → `## master...origin/master`)
  - Date: 2026-08-22
- **Scope:** Whole repository (one Go module, ~2.4k lines). No generated, vendored, or fixture trees to skip. `testdata/` is an empty untracked directory, not in git.
- **Headline mechanism:** A small, acyclic `internal/` service that honestly partitions per-repo SQLite Masters, but the **shipped replica contract, boot sequence, and test oracle have drifted from the README sqlpipe-Replica story**. Hermetic tests exist and pass only when `GOWORK=off`; default `make test` fails in this workspace; Fly is already live with no CI.
- **Highest-consequence findings:**
  - **ENT-001 (P1):** Boot backfill runs synchronously *before* `ListenAndServe`, so `/health` is dark for up to 5 minutes whenever `GITHUB_TOKEN` is set — Fly’s HTTP check can restart the machine into a loop.
  - **ENT-002 (P1):** Declared test command is not a standing oracle: inherited parent `go.work` makes `go test ./...` / `make test` fail; GitHub Actions has no test/build workflow; `master` is unprotected.
- **Unverified residue:** Whether Fly currently has `GITHUB_TOKEN` (gates ENT-001 in production); whether any Replica actually consumes `/v1` JSON vs sqlpipe `HandleMessage`; live GitHub webhook/HMAC and `/user/repos` behaviour.

## Scope and exclusions

**In scope:** `cmd/issuepipe`, `internal/{api,auth,backfill,config,store,webhook}`, `Makefile`, `Dockerfile`, `fly.toml`, `go.mod`/`go.sum`, `README.md`, GitHub repo settings.

**Excluded / not present:**

- No `vendor/`, generated code, committed fixtures, or `docs/audits/` prior reports.
- Parent workspace `/Users/marcelo/work/github.com/marcelocantos/go.work` is **not** this repo; it is cited only as the inherited `GOWORK` that breaks the shipped test command.
- sqlpipe C++ internals in module cache: used to confirm `Master.HandleMessage` exists and is unwired here; not audited as this repo’s code.
- No `hygiene.yaml`, `.github/workflows/*`, `AGENTS.md`, `CLAUDE.md`, `.dockerignore`, or git tags.

## Commands run

| Command | Version / env | Exit | Shipped vs auxiliary | Result / limitation |
|---|---|---|---|---|
| `git status --porcelain=v1 -b` | git 2.55.0 | 0 | provenance | `## master...origin/master` (clean) |
| `git rev-parse HEAD` | | 0 | provenance | `35a53e9b243fde21d79bd86c41a718f5758e1bb0` |
| `git log --pretty=format:'%h %ad %s' --date=short` | 7 commits, 2026-07-11…2026-07-26 | 0 | history | No tags (`git tag -l` empty) |
| `go version` / `go env GOWORK GOMOD` | go1.26.4 darwin/arm64 | 0 | env | `GOWORK=/Users/marcelo/work/github.com/marcelocantos/go.work` |
| `go test ./...` | inherited GOWORK | **1** | **shipped path** (`Makefile` `test`) | `pattern ./...: directory prefix . does not contain modules listed in go.work` |
| `make test` | same | **2** | **shipped** | same failure |
| `GOWORK=off gofmt -l .` | gofmt from go1.26.4 | 0 | shipped `make fmt` (forced off) | no files listed |
| `GOWORK=off go vet ./...` | | 0 | shipped `make vet` | clean |
| `GOWORK=off go test -count=1 -cover ./...` | | 0 | auxiliary (same tests, workspace-safe) | api 65.9%, auth 77.7%, backfill 23.5%, store 62.6%, webhook 71.1%; **cmd 0%, config 0%** |
| `GOWORK=off make test` | | 0 | auxiliary | `ok` ×5 packages + `✅ tests` |
| `GOWORK=off go list -f '…' ./...` | | 0 | auxiliary DAG | no internal import cycles |
| `fmt.Sscanf` probe (`go run` temp module) | | 0 | auxiliary | `repo_42.db-wal` / `-shm` / `.bak` all parse as id 42 |
| `gh repo view` / `gh api …/actions/workflows` / branch protection | gh 2.97.0 | 0 / 0 / 404 | auxiliary | public repo; only Dependabot “Dependency Graph”; **branch not protected** |
| `curl -fsS -m 10 https://issuepipe.fly.dev/health` | | 0 | **shipped live** | body `ok`, HTTP 200 |
| `govulncheck` | | n/a | unavailable | not installed; not added |
| `hygiene_check.py` | | n/a | skipped | no `hygiene.yaml` (per skill: do not initialize) |

**Limitation:** Coverage percentages are locators only. CGO sqlpipe is exercised by store tests; GitHub REST, Fly secrets, and sqlpipe replica transport are not.

## Dimension vector

First audit; no prior baseline.

| Dimension | State | Evidence summary | Change from baseline |
|---|---|---|---|
| Architecture topology | concern | Clean acyclic `internal/` DAG and per-repo Master files; README “sqlpipe Replicas” vs observed HTTP JSON export; `Master.HandleMessage` never mounted | n/a (first audit) |
| Redundancy / sources of truth | concern | Two GitHub-issue mappers; two SQL issue readers + duplicated `asString`/`asInt64`; version and T32 status in README vs binary | n/a |
| Change amplification | concern | `issues` schema, `store.Issue`, webhook parse, backfill DTO, and export DTO must move together; no migration story | n/a |
| Local code quality | healthy | Small linear packages, parameterized SQL, HMAC `subtle.ConstantTimeCompare`; leftover no-op `StripPrefix` | n/a |
| Correctness / verification | concern | Package tests pass with `GOWORK=off`; default `make test` fails; production GitHub client / `FromEnv` / process mux untested; no journey | n/a |
| Security / dependencies | concern | HMAC and Bearer scoping are real; token cache retains secrets; Docker `curl \| tar` Go toolchain; no vuln scanner | n/a |
| Build / release / operations | concern | Live Fly app + volume; no CI, no tags, no `.dockerignore`; boot order vs health checks | n/a |
| Documentation / governance | concern | README still describes T32 as future and v0.1.0; no AGENTS.md; no hygiene.yaml; unprotected public `master` | n/a |

## Observed architecture

### Entry points and deployable

One process, one Fly app (`fly.toml` `app = "issuepipe"`, region `syd`, volume `issuepipe_data` → `/data`).

- **Runtime:** `cmd/issuepipe/main.go` → `config.FromEnv` → `store.OpenCatalog` → optional backfill → `http.Server` on `LISTEN_ADDR` (default `:8080`).
- **Build:** `make build` / Docker `CGO_ENABLED=1 go build -o … ./cmd/issuepipe` (sqlpipe needs C++23 / libstdc++6; Ubuntu 24.04 build+runtime).
- **Live:** `https://issuepipe.fly.dev/health` returned `ok` (200) during this audit.

### Packages (observed DAG, no cycles)

```
cmd/issuepipe
 ├─ internal/config     (env)
 ├─ internal/store      → sqlpipe.Database + sqlpipe.Master
 ├─ internal/webhook    → store   (HMAC ingest)
 ├─ internal/backfill   → store   (GitHub list-issues)
 ├─ internal/auth       (GitHub /user + /user/repos)
 └─ internal/api        → auth, store   (Bearer export)
```

`webhook` and `backfill` do not import `auth`. Writes are HMAC-or-token-to-GitHub; reads are Bearer-to-GitHub.

### Public surfaces

| Path | Auth | Role |
|---|---|---|
| `POST /webhook/github` | `X-Hub-Signature-256` HMAC | upsert issue rows |
| `GET /health` | none | Fly liveness (`fly.toml` `http_checks`) |
| `GET /v1/me`, `/v1/repos`, `/v1/repos/{id}/issues` | `Authorization: Bearer` (or `X-GitHub-Token`) | identity + scoped JSON export |

sqlpipe’s own message API (`Master.HandleMessage`, `Master.Flush` → `[]OutMessage`) is constructed and flushed on write (`store/catalog.go`) but **no HTTP/TCP transport** from `sqlpipe/go/sqlpipe/transport` is registered.

### Cross-cutting

- **Config:** process env only (`GITHUB_WEBHOOK_SECRET` required).
- **AuthZ:** delegated to GitHub; 60s in-process cache keyed by raw token; no local ACL.
- **Persistence:** `DATA_DIR/repo_{id}.db`, `CREATE TABLE IF NOT EXISTS issues`, INTEGER PK `id` for sqlpipe + UNIQUE `issue_node_id`.
- **Ops:** `auto_stop_machines = "off"`, `min_machines_running = 1` (keep Master warm).

### Declared vs observed

| Rule | Class |
|---|---|
| Per-repo DB so unauthorized rows cannot leak via bucket-hash diffs | **Declared and observed** (`store/catalog.go` comments; `TestPerRepoPartitionAndMaster`; API 403 without listing unauthorized ids) |
| HMAC on webhook; ignore non-`issues` so GitHub does not retry | **Declared and observed** (`webhook/handler.go`; tests) |
| Replica auth is GitHub token, not local ACL | **Declared (agent guide) and observed** (`internal/auth`, `internal/api`) |
| “HTTP JSON is documented converge *equivalent*” | **Declared in `--help-agent`, observed** |
| `Repo webhooks → issuepipe (Fly Master) → sqlpipe Replicas (localhost)` | **Contradicted** — no replica transport; export is JSON |
| GitHub App / T32 “later” in README | **Contradicted** — HEAD *is* T32 user-token export; backfill still a single PAT |
| `make test` is the standing unit oracle | **Contradicted in this workspace** (GOWORK) and **unenforced** (no CI) |
| sqlift auto-migrate on open | **Deliberate exception** — comments: schemaDDL would treat sqlpipe meta tables as undesired |

## Findings

### ENT-001: Boot backfill holds off `/health` and webhook listen

- **Priority:** P1
- **Dimensions:** Correctness / verification; Build / release / operations
- **Status:** observed fact (code + Fly check config); production impact **needs verification** (`GITHUB_TOKEN` presence on Fly)
- **Evidence:**
  - `cmd/issuepipe/main.go:58-73` — if `BackfillOnStart && GitHubToken != ""`, `RunForDiscovered` with a **5-minute** timeout runs **before** the server is created.
  - `cmd/issuepipe/main.go:92-103` — `ListenAndServe` is started only after that block.
  - `fly.toml:10` — `BACKFILL_ON_START = "true"`.
  - `fly.toml:29-32` — HTTP check `GET /health` every 15s, timeout 2s.
  - Live `/health` is up *now* (token likely unset, or backfill already finished).
- **Mechanism:** A deploy/restart with a configured PAT does not bind `:8080` until GitHub pagination completes or the 5-minute context fires. Fly marks the machine unhealthy and may restart it, repeating backfill. Webhooks during that window get connection failures (GitHub retries, but the machine never becomes “ready”).
- **Blast radius:** Every Fly machine restart when `GITHUB_TOKEN` is set; webhook drops; possible restart loop. If the token is unset, this path is idle (current live `ok` is compatible with that).
- **Counterevidence checked:** Backfill errors are non-fatal (`log.Printf`, then continue) — that does **not** start the listener earlier. Tests never boot `main`. `min_machines_running = 1` does not disable health checks.
- **Smallest coherent remediation:** Bind and serve `/health` (and the webhook mux) first; run backfill in a background goroutine with the existing timeout. Optionally fail health only if the catalog cannot open, not while backfill runs.
- **Verification:** Process test: with `BACKFILL_ON_START=true` and a lister that blocks 20s, `GET /health` must return 200 within Fly’s 2s check. A regression is “listen starts after `RunForDiscovered` returns.”
- **Ratchet candidate:** `go test` in `cmd/issuepipe` asserting `/health` is reachable before a stub lister returns; CI job running that test.

### ENT-002: Shipped test oracle is not standing

- **Priority:** P1
- **Dimensions:** Correctness / verification; Build / release / operations
- **Status:** observed fact
- **Evidence:**
  - `Makefile:15-17` — `test: go test ./...` (no `GOWORK=off`).
  - `go env GOWORK` → `/Users/marcelo/work/github.com/marcelocantos/go.work`, which `use`s only `./claudia` and `./jevons`.
  - `go test ./...` and `make test` **exit 1/2**: `directory prefix . does not contain modules listed in go.work`.
  - `GOWORK=off go test ./...` **exit 0**.
  - `.github/` absent. `gh api repos/marcelocantos/issuepipe/actions/workflows` → only GitHub-managed Dependabot graph. Branch protection **404**. No tags.
- **Mechanism:** The command the Makefile (and any future CI copy-paste) declares does not run the tests in the owner’s normal workspace. There is no GitHub Action to run them on push either. Production can move (`fly deploy` from a laptop) without a green shipped-path test.
- **Blast radius:** All packages; every change. False confidence from “I ran make test” when it failed at setup, or skipping tests because they “don’t work.”
- **Counterevidence checked:** Tests themselves are real and pass with `GOWORK=off` (HMAC, upsert idempotency, partition, token scope). `make fmt`/`vet` have the same GOWORK exposure. Adding this module to the parent `go.work` would also fix *this* clone but not CI or other checkouts.
- **Smallest coherent remediation:** Prefix Makefile `go` invocations with `GOWORK=off` (or `go test` `-mod=mod` in a workflow that does not inherit the parent file). Add a GitHub Actions job that runs `make fmt vet test` on `push`/`pull_request`.
- **Verification:** `make test` exit 0 in a shell where `GOWORK` points at a workspace that does not list this module; CI required on `master`.
- **Ratchet candidate:** CI job `ci.yml#test`; hygiene `correctness.unit-tests` once `hygiene.yaml` exists; Makefile comment/invariant `GOWORK=off`.

### ENT-003: `DiscoverRepoIDs` accepts WAL and backup sidecars as repo ids

- **Priority:** P2
- **Dimensions:** Correctness / verification; Change amplification
- **Status:** observed fact
- **Evidence:**
  - `internal/store/catalog.go:115-117` — `fmt.Sscanf(e.Name(), "repo_%d.db", &id)` with **no** requirement that the whole name was consumed.
  - Auxiliary probe: `"repo_42.db-wal"`, `"repo_42.db-shm"`, `"repo_42.db.bak"`, `"repo_42.db.old"` all yield `id=42`, `err=nil`.
  - SQLite sidecars are expected next to Masters (`*.db-wal` / `*.db-shm` in `.gitignore`).
  - Callers: `internal/backfill/backfill.go:36-56` (union with `ListOpen`, then `RunRepo` per id) and `internal/api/handler.go:58-81` (union + `seen` dedupe).
  - `TestDiscoverRepoIDs` only creates `repo_42.db` (`internal/store/catalog_test.go:125-157`).
- **Mechanism:** `Sscanf` is a prefix match. A live WAL file duplicates the repo id in the discovered slice. Backfill then lists GitHub issues twice per repo (idempotent upsert, wasted API quota / time — stacks with ENT-001). A stray `repo_42.db.bak` discovers 42 even when `repo_42.db` is absent; `Get(42)` then **creates** a new empty Master.
- **Blast radius:** Cold-start backfill and `/v1/repos` listing on any volume with WAL/backup files. `Get` always opens the canonical `repo_%d.db` path, so this does **not** open the WAL as a database.
- **Counterevidence checked:** API listing dedupes via `seen`. Upsert is idempotent (`TestUpsertIdempotent`, webhook redelivery test). Duplicate ids are still extra GitHub list calls.
- **Smallest coherent remediation:** Match with `fmt.Sscanf` **and** `name == fmt.Sprintf("repo_%d.db", id)`, or `strings.CutPrefix` + `strconv` + exact suffix `.db`.
- **Verification:** Unit test with `repo_1.db`, `repo_1.db-wal`, `repo_1.db-shm` → ids `[]int64{1}` only.
- **Ratchet candidate:** that test in `store`.

### ENT-004: Auth cache retains raw tokens after TTL

- **Priority:** P2
- **Dimensions:** Security / dependencies
- **Status:** observed fact
- **Evidence:**
  - `internal/auth/github.go:37-45` — `cache map[string]cacheEntry` keyed by the Bearer token.
  - `internal/auth/github.go:75-108` — expired entries are skipped on lookup (`time.Now().Before(e.until)`) but **not deleted**. Successful resolves always `g.cache[token] = …`.
  - Default TTL 60s (`ttl()` at `internal/auth/github.go:61-66`). `Invalidate` exists (`internal/auth/github.go:120-125`) but **api.Handler never calls it**.
  - `internal/api/handler.go:33-43` — every `/v1/*` call passes the raw token into `Resolve`.
- **Mechanism:** The Fly VM is kept warm (`auto_stop_machines = "off"`). Every distinct valid token used remains in heap until process restart, including after access should have expired. A memory dump, crash report, or future pprof endpoint would leak GitHub PATs. Cache size grows with unique users, not with TTL.
- **Blast radius:** All Replica callers’ GitHub tokens; long-lived Master process.
- **Counterevidence checked:** Failed tokens are not cached (`fetchUser` error returns before insert). TTL does limit **authorization staleness** to ~60s (revoked token may work until expiry — accepted). Tests use `TTL: 0`, which still becomes 60s (`ttl()` treats `<=0` as default), so expiry/eviction is untested.
- **Smallest coherent remediation:** Key the cache by a hash of the token; delete expired entries on access (or a periodic prune); optionally cap map size. Call `Invalidate` on GitHub 401.
- **Verification:** Test that after TTL a token is absent from the map (or only a hash remains); test 401 invalidates.
- **Ratchet candidate:** auth unit test + `go vet` cannot decide this; keep as a test.

### ENT-005: Issue representation has two writers and two readers

- **Priority:** P2
- **Dimensions:** Redundancy / sources of truth; Change amplification
- **Status:** observed fact
- **Evidence:**
  - Writers to `store.Issue`: `internal/webhook/parse.go:13-70` (`issuesEvent`) vs `internal/backfill/backfill.go:150-204` (`ghIssue`). Parallel label JSON, user.login, node ids. Backfill skips PRs (`PullRequest != nil`); webhook does not (relies on `X-GitHub-Event: issues`).
  - Readers: `internal/store/catalog.go:207-235` (`GetIssue`, includes `raw_json`) vs `internal/api/handler.go:143-169` (`listAllIssues` raw SQL, **omits** `raw_json`) plus a second copy of `asString`/`asInt64` (`internal/api/handler.go:171-196` vs `internal/store/catalog.go:237-262`).
  - Schema owner: `internal/store/schema.go:15-31` (`IssuesDDL`).
- **Mechanism:** Adding a column or renaming a GitHub field requires coordinated edits in DDL, `Issue`, webhook parse, backfill mapper, `GetIssue` SELECT, export SELECT, and `issueDTO`. The copies have already diverged (PR skip; `raw_json` on disk but not exported; backfill ignores `json.Marshal` errors, webhook does not).
- **Blast radius:** Any issue-schema or GitHub-payload change; export vs ingest inconsistency.
- **Counterevidence checked:** `store.Issue` is a single struct type (good). Webhook vs list-issues payload shapes are not identical (webhook has `repository.id`; list has no `repository` object) — some duplication is structural. Still, label/user/state mapping is copy-paste. Export omitting `raw_json` looks deliberate (smaller DTO) but is undocumented in README.
- **Smallest coherent remediation:** One `IssueFromGitHub` mapper used by webhook + backfill (PR skip as a flag). Store owns `ListIssues(repo)` so api does not reimplement SQL or cell coercion.
- **Verification:** Tests that a backfill JSON fixture and a webhook fixture with the same issue fields produce equal `store.Issue` (except `RawJSON`); api export uses that lister.
- **Ratchet candidate:** a `TestIssueMapperParity` fixture pair; optional grep ratchet that `listAllIssues` / duplicate `asInt64` stay gone.

### ENT-006: README and version strings are a second, stale product

- **Priority:** P2
- **Dimensions:** Documentation / governance; Architecture topology
- **Status:** observed fact
- **Evidence:**
  - `README.md:3-9` — “sqlpipe Master” pipeline into “sqlpipe Replicas (localhost)”.
  - `README.md:12-19` — “A GitHub App is deferred until bullseye 🎯T32”; “later auth (🎯T32)”.
  - `README.md:21-25` — “Live: https://issuepipe.fly.dev”; “**v0.1.0** tests cover …”.
  - README documents webhook + env only; **no `/v1`**.
  - `cmd/issuepipe/main.go:35` — `issuepipe 0.2.0`.
  - HEAD subject: `T32: authorized Replica export API with GitHub identity scope`.
  - `cmd/issuepipe/main.go:138-152` — agent guide correctly describes Bearer `/v1` as “documented converge equivalent”.
  - `Master.HandleMessage` in sqlpipe v0.28.0 is unused (only `NewMaster` + `Flush` in `internal/store/catalog.go:77` and `internal/store/catalog.go:181`).
  - No git tags; binary version is a string literal.
- **Mechanism:** Operators and agents reading README will not configure Replica auth, will think App install is still the next step, and will expect a sqlpipe transport that this process does not serve. `--version` and README already disagree.
- **Blast radius:** Anyone integrating a Replica (bullseye T32/T33); release notes; Fly operators.
- **Counterevidence checked:** `--help` / `--help-agent` match the code. Transport decision comment (2026-07-18) was true before commit `35a53e9`; README was not updated in that commit (`git log -- README.md`: `c339155`, `33f36e2` only).
- **Smallest coherent remediation:** Point README at the same surfaces as `helpText` (webhook, `/health`, `/v1/*`); state that sqlpipe Master is in-process (Flush) and Replica protocol is not served yet; bump documented version to `0.2.0` or drive `--version` from one file.
- **Verification:** A test or `make` check that `README` / `--version` share one version token; doc examples include `/v1/repos`.
- **Ratchet candidate:** `command:` evidence that `./bin/issuepipe --version` matches a single `VERSION` file; optional README link check.

### ENT-007: Docker toolchain pin can drift from `go.mod` and is unsigned

- **Priority:** P2
- **Dimensions:** Security / dependencies; Build / release / operations
- **Status:** observed fact
- **Evidence:**
  - `Dockerfile:10-11` — `curl -fsSL https://go.dev/dl/go1.25.7.linux-amd64.tar.gz | tar -C /usr/local -xz` (no checksum).
  - `Dockerfile:3` and `Dockerfile:21` — `FROM ubuntu:24.04` (moving tag, no digest).
  - `go.mod:3` — `go 1.25.7` (matches today).
  - No `.dockerignore` (build context includes `.git` and tests).
- **Mechanism:** Image builds trust the tarball HTTPS body. `go.mod` and the curl URL are two pins; bumping one leaves the other serving an old/new toolchain (`go build` inside Docker uses the curl-installed compiler). Unpinned Ubuntu 24.04 changes underfoot.
- **Blast radius:** Every `fly deploy` image; supply chain of the public live service.
- **Counterevidence checked:** Build and runtime share Ubuntu 24.04 so glibc/libstdc++ match (intentional, `Dockerfile:1-2` and git history `0bc3469`). `go.mod` and curl URL currently agree on 1.25.7.
- **Smallest coherent remediation:** `SHA256` of the Go tarball in Docker (or `COPY` a local toolchain); pin `ubuntu@sha256:…`; add `.dockerignore`. Prefer one documented Go version (ARG from `go.mod`).
- **Verification:** Docker build fails if checksum mismatches; CI `go version` inside the image equals `go.mod`.
- **Ratchet candidate:** CI job building the Dockerfile; file rule that `Dockerfile` contains `sha256`.

### ENT-008: `issues` schema cannot evolve under the chosen open path

- **Priority:** P2
- **Dimensions:** Change amplification; Correctness / verification
- **Status:** observed fact (today’s DDL); inference (next column change)
- **Evidence:**
  - `internal/store/schema.go:12-14` and `internal/store/catalog.go:67-76` — `OpenDatabase` **without** schemaDDL because sqlift would treat sqlpipe `_sqlpipe_meta` as undesired; then `db.Exec(IssuesDDL)` where DDL is `CREATE TABLE IF NOT EXISTS`.
  - Live volumes already persist `repo_*.db` (`fly.toml` mount). `IF NOT EXISTS` is a no-op on existing tables.
- **Mechanism:** Adding `assignee` / comments / a CHECK constraint does not migrate on-disk Masters. Two-step open (sqlpipe then ad-hoc Exec) has no versioned issues-schema besides “table exists.”
- **Blast radius:** Every per-repo file on the Fly volume; all ingest and export queries (ENT-005).
- **Counterevidence checked:** Comments document the sqlift conflict; INTEGER PRIMARY KEY + UNIQUE `issue_node_id` is required by sqlpipe and is correct for v0. No second DDL exists yet — residue is future, not current corruption.
- **Smallest coherent remediation:** Version the issues schema explicitly (pragma/user_version or a tiny `issues_meta` row) and apply additive `ALTER TABLE` in `Get`; or teach open to run sqlift **only** on the `issues` table. Do not pass full-DB schemaDDL.
- **Verification:** Test that opening a DB created with the old DDL grows the new column; regression is “old file missing column, SELECT fails.”
- **Ratchet candidate:** store test with a golden v0 SQLite file in `testdata/`.

### ENT-009: Production GitHub HTTP, config, and process mux have no oracle

- **Priority:** P2
- **Dimensions:** Correctness / verification
- **Status:** observed fact
- **Evidence:**
  - `GOWORK=off go test -cover`: `cmd/issuepipe` 0% (no test files), `internal/config` 0% (no test files), `internal/backfill` 23.5% — `TestColdStartBackfillReconstructs` uses `fakeLister` only (`internal/backfill/backfill_test.go:14-20` and `40-53`). `GitHubAppClient.ListIssues` (`internal/backfill/backfill.go:98-178`) is untested.
  - `config.FromEnv` (`internal/config/config.go:31-50`) untested (required secret, `BACKFILL_ON_START` parse).
  - Mux wiring, `StripPrefix`, backfill-before-listen (ENT-001) untested.
  - Auth/API tests use `httptest` GitHub, not `api.github.com`. No journey hitting Fly + real GitHub.
- **Mechanism:** Pagination, status-code handling, and env parse can break without failing `make test`. Owner-visible paths (webhook from GitHub → Fly → `/v1` export) have hermetic slices only.
- **Blast radius:** Cold-start reconstruction and process boot — the two paths that already interact badly (ENT-001).
- **Counterevidence checked:** Webhook HMAC/idempotency, store partition, and token isolation **are** tested on the hermetic path and would catch many ingest bugs. journeys.md would call a Fly+GitHub slice a journey; none exists. Live `/health` was checked once manually (not a gate).
- **Smallest coherent remediation:** `httptest` for `GitHubAppClient` (pagination + PR skip + non-200). `FromEnv` table tests. `cmd` test for health-before-backfill. Optional thin journey: signed webhook to local binary → `/v1` with stub GitHub.
- **Verification:** Coverage of `ListIssues` and `FromEnv` on `go test`; a cmd test failing if listen is after blocked backfill.
- **Ratchet candidate:** `go test` cover profile floors for `backfill`/`config`/`cmd` once baselines are frozen from CI, not from this audit’s inventory.

### ENT-010: No-op `StripPrefix` documents a mux that does not exist

- **Priority:** P3
- **Dimensions:** Local code quality
- **Status:** observed fact
- **Evidence:** `cmd/issuepipe/main.go:81-86` comments “Mount with a prefix stripper so Handler sees `/v1/...`” then `http.StripPrefix("", &api.Handler{...})`. Empty prefix is a no-op. `api.Handler.ServeHTTP` (`internal/api/handler.go:28-32`) trims `/v1` itself. Tests call `h.ServeHTTP` with `/v1/repos` directly, not through this mount.
- **Mechanism:** A later edit that *does* strip `/v1` at the mux would double-trim and 404 all Replica routes (`path` would lose the prefix the switch expects).
- **Blast radius:** `/v1/*` only, on process wiring change.
- **Counterevidence checked:** Current requests work because of the no-op plus handler-side trim. Help text paths are `/v1/...`.
- **Smallest coherent remediation:** Delete `StripPrefix` and the comment, or strip `/v1` once at the mux and stop trimming in the handler.
- **Verification:** `cmd` or `api` test through `http.NewServeMux` as `main` does.
- **Ratchet candidate:** that mux-level test.

## Redundancy and competing-source-of-truth inventory

| Fact | Owners | Drift already? | Notes |
|---|---|---|---|
| Issue row shape | `schema.go` DDL, `store.Issue`, webhook `issuesEvent`, backfill `ghIssue`, `issueDTO` | yes (PR skip, `raw_json`) | ENT-005 |
| SQL cell coercion | `store.asString/asInt64`, `api.asString/asInt64` | copies identical today | ENT-005 |
| Catalog id union (disk ∪ open) | `backfill.RunForDiscovered`, `api.listRepos` | API dedupes, backfill also has `seen` | related to ENT-003 |
| Product version | `main.go` `0.2.0`, README `v0.1.0`, no git tags | yes | ENT-006 |
| T32 / GitHub App status | README “deferred”, HEAD implements user-token export, backfill still one PAT | yes | ENT-006 |
| Go toolchain | `go.mod` 1.25.7, Dockerfile curl 1.25.7 | aligned today | ENT-007 |
| Default GitHub API URL | `config` default, `auth.base()`, `backfill` empty-BaseURL | runtime uses `cfg.GitHubAPI` from main | benign fallbacks |
| Replica contract | README sqlpipe Replicas vs agent guide HTTP equivalent vs unused `HandleMessage` | yes | architecture + ENT-006 |

**Deliberate duplication:** webhook vs list-issues JSON shapes (GitHub’s two APIs). HMAC `SignBody` vs `VerifySignature` share the MAC construction — tests need the signer.

## Healthy structure worth retaining

- **Acyclic `internal/` layout** with store at the bottom and cmd as the only composer (`go list` DAG).
- **Per-repo files + INTEGER PK + `issue_node_id` UNIQUE** — required for sqlpipe and for T32 isolation; `TestPerRepoPartitionAndMaster` and API 403-without-404-leak (`internal/api/handler.go:101-105`, `internal/api/handler_test.go:90-97`) enforce it.
- **HMAC verify** uses `crypto/subtle.ConstantTimeCompare` (`internal/webhook/hmac.go:34`); tests reject mismatch, missing prefix, empty secret, and still accept a valid issues event (`internal/webhook/handler_test.go:36-81`).
- **Parameterized upsert** (`internal/store/catalog.go:147-178`) + idempotent redelivery test.
- **Webhook ignore path** for non-`issues` / incomplete payloads returns 200 so GitHub does not retry (`internal/webhook/handler.go:48-71`).
- **sqlift exception is documented** rather than silently disabling migrate (`internal/store/schema.go:12-14`, `internal/store/catalog.go:67-68`).
- **Secrets not in git** (`.gitignore` `.env`; `GITHUB_WEBHOOK_SECRET` required at boot — `internal/config/config.go:47-49`).
- **Fly keep-warm + volume + TLS** match “Master must not cold-start under webhook load” (`fly.toml:16-19,34-36`).
- **Agent guide in the binary** (`--help-agent`) matches observed `/v1` authz better than README — keep that as the accurate surface, then fix README (ENT-006).

## Hygiene posture

**Hygiene posture not declared.** No `hygiene.yaml` at repo root. Per the hygiene skill this audit did **not** initialize one and did not run `hygiene_check.py`.

Informal overlay (not a validator result): LICENSE + README + `.gitignore` exist; tests exist but the declared command is not standing (ENT-002); no CI scanners, no SBOM, no fuzz, no branch protection. Overlap with entropy: ENT-002/007/009 are the items a future `hygiene.yaml` would encode as `correctness.unit-tests` (CI job), `security.image-pin`, `build.ci`.

Ratchet candidates from findings (do not write them until asked): Makefile `GOWORK=off`; GitHub Actions `make fmt vet test`; DiscoverRepoIDs exact-name test; health-before-backfill cmd test.

## Oracle coverage and residue

| Property | Decision today |
|---|---|
| HMAC rejects bad signatures; accepts good `issues` events | Hermetic shipped tests (`webhook`) — green under `GOWORK=off` only |
| Upsert idempotent; per-repo isolation | Hermetic `store` + webhook redelivery |
| Export scoped to GitHub-visible repo ids | Hermetic `api`/`auth` with fake GitHub |
| `DiscoverRepoIDs` name matching | Partial (happy path only) — ENT-003 |
| `GitHubAppClient` pagination / errors / PR skip | **Nothing** — ENT-009 |
| `config.FromEnv` required secret / bool parse | **Nothing** |
| Process: health/webhook listen vs backfill order | **Nothing** (ENT-001) |
| Live GitHub webhook → Fly volume | Manual residue; `/health` 200 only |
| Live GitHub `/user` + `/user/repos` vs PAT scopes | **Nothing** (hermetic fakes cannot decide) |
| sqlpipe Replica `HandleMessage` converge | **Nothing** — surface not served |
| `make test` in owner workspace / CI | **Fails / absent** — ENT-002 |
| Dependency vulns | **Nothing** (`govulncheck` not installed) |
| Image/toolchain checksum | **Nothing** — ENT-007 |
| Schema migrate forward | **Nothing** — ENT-008 |

**Owner residue (intent, not mechanical leftover):**

1. Is HTTP JSON `/v1` the lasting Replica contract, or will sqlpipe `HandleMessage` transport be mounted (and README’s pipeline become true)?
2. Should backfill use GitHub App installation tokens per repo, or remain a single PAT?
3. Fix GOWORK via Makefile `GOWORK=off`, or add this module to the parent `go.work` (CI still needed either way)?
4. Accept Fly always-on cost vs allowing auto-stop now that boot/health is understood?

Failed/skipped checks: default `make test` (GOWORK); `govulncheck` unavailable; `hygiene_check.py` skipped (undeclared); no architecture-test framework in repo.

## Remediation sequence

1. **Repair the oracle seam:** `GOWORK=off` (or equivalent) on Makefile `fmt`/`vet`/`test`/`build`; add CI that runs them on push. Cmd test: `/health` before a blocking backfill (closes ENT-001 + ENT-002 together).
2. **Boot order:** start the HTTP server first; background backfill (ENT-001). Confirm Fly secret posture (`GITHUB_TOKEN` set or not).
3. **Converge issue mapping and catalog listing:** one GitHub→`store.Issue` mapper; `Catalog.ListRepoIDs()` with exact `repo_%d.db` match; api lists via store (ENT-003, ENT-005).
4. **Auth cache:** hash keys + eviction (ENT-004).
5. **Docs/version:** README = helpText; single version string (ENT-006). Decide Replica transport; if HTTP-only, say so in README and keep `Flush` as future-proofing.
6. **Dockerfile pin + `.dockerignore`** (ENT-007). Schema version hook before the next column (ENT-008).
7. **Ratchet** the Makefile/CI/name-match/health-before-backfill tests. Declare `hygiene.yaml` only when those jobs exist, with floors that match reality.
8. Re-run this audit on the same finding IDs and dimension definitions.

Do not apply this sequence in the audit itself.
