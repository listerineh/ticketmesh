# ticketmesh — agent rules

A distributed ticketing backend for flash sales: Go (gateway, auth, sidecar, inventory, promotions, reporting), Python/FastAPI (orders, payments), Node/TS Fastify (catalog, notifier), NATS JetStream locally and Pub/Sub on GCP. The frontend is TicketStudio (`~/code/personal/ticketstudio`).

## This repo

- **Docs:** `docs/spec.md`, `docs/plan.md` (phases, follow-ups), `docs/architecture.md`, `docs/adr/`, `docs/verified-facts.md`, `README.md` + `README.es.md`.
- **Commit scopes:** gateway, auth, sidecar, catalog, inventory, promotions, reporting, orders, payments, notifier, contracts, e2e, load, terraform, compose, adr, repo.
- **Tests:** `make test-<service>` for unit suites, `make test-<service>-it` for integration (Docker, owner), `make e2e` (owner), `make load` (owner).
- **GCP cost stays as close to $0 a month as possible** (spec and ADR 0003): prefer scale-to-zero and free tiers, and say what anything new would cost.
- **Terraform:** never apply; `make tf-check` (fmt, validate, tflint, trivy, `terraform test`) and plan only.
- **Contracts** live in `contracts/` and are copied byte for byte into TicketStudio; the `contracts` CI job compares v1 files against the previous push, so a push that repairs a broken v1 goes red once. Breaking changes get a new version beside a frozen one.

## How we work (both repos)

ticketmesh (the backend, `~/code/personal/ticketmesh`) and TicketStudio (the SvelteKit frontend, `~/code/personal/ticketstudio`) are built together, step by step, as portfolio pieces. The owner wants to watch each piece being built and to back every claim with something measured. These rules are the same in both repos' `AGENTS.md`; keep them in sync.

### Talking to the owner

- Reply in Spanish, short. Code, docs, commit messages and comments stay in English (READMEs have an `.es.md` twin).
- Explain each piece before or while building it; stop at every task and checkpoint boundary and say what comes next.
- Every command handed to the owner starts in the repo's local folder: `cd ~/code/personal/<repo> && …`, one fenced `bash` block per command.
- Hand the owner **one command at a time** and wait for its result before giving the next.
- Test first, push after: the owner runs the tests for a change (e2e, scans, reports) before `git push`, so a push command comes only once the tests of what it pushes have passed.
- State what was verified and what was not. A number goes in a reply or a doc only once it has been measured.

### Spec, plan, slices

- Gated flow: spec → plan → tasks. A phase (ticketmesh) or a module phase (TicketStudio F1, F2, F3…) is split into slices; each slice into tasks; each slice ends in a checkpoint.
- Before a slice starts, its plan lists the decisions it needs, marked **proposed**. Nothing is built until the owner confirms them; the plan then says "confirmed by the owner on <date>".
- **Ask first** before: adding or upgrading a dependency (security fixes included, say which advisory), changing a contract beyond what the approved plan says, changing a performance or bundle budget, relaxing or retrying a test to get CI green.
- Follow-ups the owner raises, and problems noticed along the way that are not this task, go to `tasks/todo.md` (TicketStudio) or `docs/plan.md` (ticketmesh) under Follow-ups, not into the current change.

### Every task

- Tests accompany every behaviour change; run them before saying it is done.
- Update every doc the change makes stale, in the same commit or a `docs(...)` commit right after: `README.md` and `README.es.md` (in sync: status, roadmap and service tables, Mermaid diagrams with planned parts dashed), architecture docs and diagrams, specs and their contract tables, plans and todos, contract READMEs, ADRs, and `docs/verified-facts.md`.
- `docs/verified-facts.md`: dated entries of what was measured, by whom (sandbox or the owner's run), with the numbers. READMEs link to it instead of making new claims.
- One commit per task (plus its docs commit). Owner-run results (e2e, load, Lighthouse) go in a separate `docs(...)` commit afterwards.

### Every checkpoint (one per slice, before the next slice starts)

Each is a line item; the checkpoint is not done until all are:

1. **CI of both repos is green.** Read the latest runs of both, fix what is red (in either repo, whatever caused it), and wait for the fixed runs to pass.
2. **Contracts are identical in both repos** (`contracts/`: every schema and example byte for byte).
3. **e2e passes on both stacks**: TicketStudio against the mock and against ticketmesh (`E2E_GATEWAY=real`), ticketmesh's `make e2e`; budgets and axe results recorded. Never mark a slice or phase done without e2e.
4. **Docs are improved, not only patched**, in both repos: READMEs en/es (status, roadmap, diagrams, how to run, numbers linked to verified-facts), architecture, specs, plans, ADRs, contracts READMEs. One `docs(...)` commit per repo.
5. **Architecture and process review**: does the design still match the docs and the ADRs; is anything flaky, slow or stale that should become a follow-up.
6. **Plan the next slice in detail**, with its decisions marked proposed, for the owner to confirm.

### Commits and git

- Conventional Commits, header ≤ 72 characters, scopes from the repo's `commitlint` config (enforced by `.githooks/commit-msg` and CI). No attribution lines.
- Run the formatter before committing (CI fails on unformatted files).
- Commit only the files of the task; never `git add -A` blindly.
- The owner pushes. Never amend or rewrite a commit after handing over its push command; fix forward. No force pushes.

### Who runs what

The agent's sandbox has no Docker, no `gh` (its config is unreadable), no Go module or toolchain downloads (TLS fails), and no browsers for Playwright. So:

- **The owner runs**: `git push`, Docker and Compose, `make e2e`, `make load`, Playwright (`npm run test:e2e`, `E2E_GATEWAY=real npx playwright test`), Chromium component tests, Lighthouse, `go get` / `go mod tidy`, `buf generate`, Terraform init and checks.
- **CI is read through the public GitHub API** (runs, jobs, `check-runs/{id}/annotations`); for full logs, ask the owner for `gh run view <id> --log-failed` saved to a file the agent can read.
- Sandbox prefixes: Node `PATH=$HOME/.nvm/versions/node/v24.14.1/bin:$PATH`; Go `GOCACHE=$TMPDIR/gocache`; npm `npm_config_cache=$TMPDIR/npm-cache`; uv `UV_CACHE_DIR=$TMPDIR/uv-cache`.

### Dependencies and security

- New dependencies wait out a cooldown: TicketStudio installs with a 14-day `--before`, the owner's npm config refuses very new releases, and uv uses `exclude-newer`. Pin versions.
- Check new or upgraded Go modules against OSV before committing; `go mod tidy` can pick vulnerable `x/net`, `x/crypto` or `klauspost/compress` versions. CI runs `govulncheck@latest`, so a new advisory can turn a docs-only push red: fix it in the next commit.
- Never read or commit secrets, `.env*`, keys, Terraform state or tfvars.
