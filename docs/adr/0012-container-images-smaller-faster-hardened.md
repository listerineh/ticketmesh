# ADR 0012 — Container images: smaller, faster to build, hardened

- Status: accepted (all 11 decisions confirmed by the owner on 2026-12-14, `docker/setup-buildx-action` included); built task by task in `docs/plan.md`
- Date: 2026-12-14
- Builds on: [ADR 0009](0009-gcp-cloud-run-and-pubsub.md) (the same images run on Cloud Run)

## Context

The owner asked (2026-12-14) for a plan to make the images lighter and quicker to build, and safer. Today's seven Dockerfiles already do the basics:

| Service                                   | Build stage                                   | Runtime image                                 | User           |
| ----------------------------------------- | --------------------------------------------- | --------------------------------------------- | -------------- |
| gateway, inventory, identity (auth + sidecar) | `golang:1.27.5-bookworm`, static binary       | `gcr.io/distroless/static-debian12:nonroot`   | nonroot        |
| catalog, notifier                         | `node:22.13.1-bookworm-slim`, two `npm ci`     | `gcr.io/distroless/nodejs22-debian12:nonroot` | nonroot        |
| orders, payments                          | `python:3.12.11-slim-bookworm` with uv 0.13.1 | `python:3.12.11-slim-bookworm`                | uid 10001      |

What reading them, `docker-compose.yml`, the CI workflow and the build log of `make up` (2026-12-14) shows:

1. **The identity image is built six times.** auth, auth-keygen and the five sidecars each have `build: ./identity`; BuildKit reuses the layers, but exports the same image under six names on every `make up`.
2. **No build cache survives in CI.** The e2e job runs `docker compose up -d --build` on a fresh runner, so every run downloads every base image and every dependency and compiles everything.
3. **Dependency downloads are not cached between local builds either** once a lockfile changes: no BuildKit cache mounts for npm, Go modules and Go's build cache, or uv.
4. **Base images are pinned by tag, not digest.** A tag can be moved, so two builds of the same commit may differ. The Node runtime (`nodejs22-debian12:nonroot`) is not pinned at all: it follows whatever Node 22 the distroless team ships, while the build stage stays on 22.13.1.
5. **Nothing updates the base images.** 22.13.1, 3.12.11 and 1.27.5 only move when someone edits them, so their fixed CVEs never arrive on their own.
6. **The images are not scanned.** Trivy (0.76.0, checksum-verified) runs in CI for Terraform only; the built images, and the Dockerfiles as configuration, are never checked. Go code is checked by govulncheck, Node and Python dependencies by `npm audit` and the lockfiles, but not the OS packages in the images.
7. **The Python runtime keeps a shell, apt and pip,** which the services never use. The Go and Node images have none of them.
8. **The containers run with Docker's default privileges** in Compose: writable root filesystem, default capabilities, `no-new-privileges` off.
9. **A rebuilt catalog left its sidecar behind** (2026-12-11 and again on 2026-12-14, `docs/plan.md`'s follow-up): `catalog-sidecar` shares catalog's network namespace (`network_mode: service:catalog`), so recreating catalog alone strands it, and `make up` once left the old catalog running.
10. **The Go services copy their tests into the build** (`COPY . .` with a `.dockerignore` of only `*.md` and `Dockerfile`), so editing a `*_test.go` file invalidates that layer and rebuilds the binary. The Node services copy only `src/` and the Python ones already exclude `tests`.

No size or build time is known yet: none has been measured. A number goes in this ADR or the README only once it is (`docs/verified-facts.md`).

## Decision

Confirmed by the owner on 2026-12-14, all eleven as proposed.

1. **Measure first, then judge every change against it.** A script, `scripts/image-report.sh`, prints each image's size (uncompressed, and compressed as `docker save | gzip` gives it), its layer count, and three build times: cold (`docker compose build --no-cache` with base images pulled), warm with nothing changed, and warm after a one-line change in one service. CI records the e2e job's "start the stack" step. The owner runs it before and after; the numbers go in verified-facts. Size and time targets are set by the owner after this baseline, not guessed now.
2. **Build the identity image once.** One service builds `./identity` and names it (`image: ticketmesh-identity:local`); auth, auth-keygen and the sidecars use that image with no `build:` of their own. Six exports become one.
3. **BuildKit cache mounts for every package manager:** `RUN --mount=type=cache,target=/root/.npm` for `npm ci`; `/go/pkg/mod` and `/root/.cache/go-build` for `go mod download` and `go build`; `/root/.cache/uv` for `uv sync`. A changed lockfile then downloads only what changed, and a Go rebuild recompiles only changed packages. Nothing from the cache reaches the runtime image.
4. **Tighter `.dockerignore` files:** in the Go services, tests (`*_test.go`, `testdata/`) and editor and VCS files out of the context, so a test edit does not rebuild an image; the same list checked in the others.
5. **Every base image pinned by digest** (`FROM image:tag@sha256:…`), in the Dockerfiles and in Compose's infrastructure images (Postgres, MongoDB, NATS, the OTel collector, Jaeger, Prometheus, Grafana). The Node build stage and the distroless Node runtime are pinned to the same Node release, so code is compiled and run on one version.
6. **Base images updated by Dependabot,** with GitHub's `docker` ecosystem (one entry per service directory, plus `docker-compose.yml`), weekly, grouped, and with a 14-day cooldown so a fresh release waits as dependencies do. This adds `.github/dependabot.yml`, a configuration file and no new dependency; its pull requests go through the same CI.
7. **Images scanned in CI with the Trivy already installed:** after the e2e job builds the stack, `trivy image --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1` on each of the seven images, and `trivy config` on the Dockerfiles (built 2026-12-14 as `scripts/scan-images.sh`; its first run failed catalog and notifier, 8 fixable HIGH and CRITICAL in libc6 and libssl3, and orders and payments, 62 in Debian packages of `python:3.12.11-slim`, so the owner approved the same day: Python 3.12.16-slim-bookworm, and the distroless runtimes on Debian 13, `nodejs22-debian13` and `static-debian13`, since Google stopped updating the debian12 ones (last `nodejs22-debian12` on 2026-02-14, now tagged `deprecated-public-image`); the `nodejs22-debian13` digest was 5 days old, inside the 14-day cooldown, an exception the owner approved for a security fix; Python 3.12.16 still left 16 fixable HIGH in Debian 12 packages fixed after the image was published (util-linux, glibc, pam, zstd, zlib), so the Python runtime stage runs `apt-get upgrade` before it is trimmed (owner's choice, 2026-12-14): Debian's packages in those two images then come from bookworm-security at build time, not from the digest alone, also `make scan-images`; Trivy has no scanner for Compose files, so the Compose file's least-privilege settings are held by review and by `make e2e` running under them). A CycloneDX SBOM per image is kept as a workflow artifact. A new advisory can turn CI red without a code change, as govulncheck already can: fixed forward in the next commit (the repo's rule).
8. **The Python runtime trimmed:** the runtime stage removes pip, setuptools, `ensurepip` and apt's lists, and is copied into an empty image as one layer; the venv's compiled extensions are stripped of their symbol tables in the build stage (`strip --strip-unneeded`, `binutils` installed there only, auditwheel's `*.libs/` left alone; added 2026-12-14 when the first measurement gave 2.5–2.8%, short of the 5% target) (built 2026-12-14: deleting files in a later layer leaves them in the base layer, so the image would not get smaller; the trimmed stage is identical in orders and payments, which share that layer); the shell stays, since `python:slim` has no distroless equivalent on 3.12 (distroless ships the Debian 12 Python, 3.11). Chainguard's or Wolfi's Python images would remove the shell too, but add an image supplier: left for a later ADR if the scan of item 7 finds what trimming cannot fix.
9. **Least privilege in Compose,** for every service of ours: `read_only: true` with a `tmpfs` for `/tmp` where a service writes, `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`. A service that needs more says why in a comment. Cloud Run already runs each container in its own sandbox; Terraform keeps its settings.
10. **A sidecar follows its service:** each sidecar that shares a namespace declares `depends_on: {<service>: {condition: service_healthy, restart: true}}`, so Compose recreates it when its service is recreated. `make up` ends with a check that every running container uses the image its service just built, and names the service and the fix when one does not.
11. **CI keeps the layer cache between runs:** the e2e job builds with Docker Buildx and GitHub's cache (`cache-from`/`cache-to: type=gha`, one scope per service), then starts the stack without `--build`. This needs `docker/setup-buildx-action`, pinned by commit SHA: a new action, so the owner's OK first. Built 2026-12-14: the gha cache also needs the Actions runtime token, which GitHub gives only to actions, so `actions/github-script` (owner's OK the same day) exports it; both are pinned by commit SHA, and the per-service cache settings live in `docker-compose.ci.yml`, which only CI loads. The exported token stays in the environment of the job's later steps; GitHub masks it in logs and it expires with the run, the same trade-off `crazy-max/ghaction-github-runtime` makes. Measured in CI on 2026-12-14: building the seven images takes 112 s on a cold cache and 20 s on a warm one; build plus start, 175 s and 80 s (169 s before, with `--build`).

Rejected for now:

- **Bundling the Node services into one file** (esbuild) to drop `node_modules`: the OpenTelemetry SDK is loaded with `--import` and patches modules by name, which bundling breaks. Revisit if item 1 shows `node_modules` is most of those images.
- **Alpine (musl) runtimes:** the Go binaries are static and already on distroless; for Node and Python, musl changes behaviour (DNS, native wheels) for little gain over distroless and slim.
- **One multi-service image:** it would shrink the registry, but couples the services' releases, against ADR 0009's one Cloud Run service per image.

## Consequences

- **Builds become reproducible and auditable:** the same commit gives the same images; each image has an SBOM and a scan result.
- **Faster rebuilds** locally and in CI: how much faster is item 1's number, measured before and after, not claimed here.
- **More pull requests:** Dependabot's base-image updates arrive weekly, grouped; each needs CI to pass and a merge.
- **CI can turn red with no code change** when a new HIGH or CRITICAL CVE with a fix lands in a base image. The fix is a digest bump, which Dependabot usually opens first.
- **Debugging a running container is harder** with read-only filesystems and no capabilities: `docker compose exec` into a distroless image already has no shell, and logs, traces and metrics remain the way in (ADR 0003).
- **Order of work:** items 1 to 4 and 10 change only how images are built and started; items 5 to 9 and 11 change what ships and what CI runs. Each lands as its own task with its before-and-after numbers (`docs/plan.md`).
