# syntax=docker/dockerfile:1
FROM python:3.12.16-slim-bookworm@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64 AS deps
COPY --from=ghcr.io/astral-sh/uv:0.13.1@sha256:4a1f3666816dafadd20ceb71eac9a7d56d7ef30279f7d64048519ab901ada336 /uv /usr/local/bin/uv
# binutils for `strip`, in this stage only: the runtime copies just the venv from here.
RUN apt-get update \
 && apt-get install --yes --no-install-recommends binutils=2.40-2 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /app
# uv's cache lives in a cache mount, so packages are copied (not linked) into the venv.
ENV UV_COMPILE_BYTECODE=1 UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=never
# Dependencies only, exactly as locked: this stage changes only with uv.lock.
COPY pyproject.toml uv.lock ./
# Compiled extensions ship with their symbol tables; the runtime never needs them (ADR 0012,
# item 8). Libraries vendored by auditwheel (`*.libs/`) are left alone: patchelf rewrote them,
# and strip can corrupt such files.
RUN --mount=type=cache,target=/root/.cache/uv uv sync --frozen --no-dev --no-install-project \
 && find .venv -type f -name '*.so*' -not -path '*.libs/*' -exec strip --strip-unneeded {} +

FROM deps AS build
# Then the project itself, installed as a wheel, and moved out of the venv so the
# runtime image gets it as its own small layer: a code change does not re-export
# the dependencies (ADR 0012). Python 3.12 is pinned by requires-python.
COPY src ./src
COPY gen ./gen
RUN --mount=type=cache,target=/root/.cache/uv uv sync --frozen --no-dev --no-editable \
 && mkdir /project \
 && cd .venv/lib/python3.12/site-packages \
 && mv orders ticketmesh ticketmesh_orders-*.dist-info /project/

# The runtime, patched and trimmed: Debian's security updates applied at build time (the
# image's own packages lag behind bookworm-security; ADR 0012, item 7), then no pip,
# ensurepip or apt lists (nothing installs at run time), and
# one user for the service. Deleting in a later layer would not make the image smaller, so
# the trimmed filesystem is copied into an empty image as one layer (ADR 0012, item 8). The
# stage is the same in orders and payments, so both images share that layer.
FROM python:3.12.16-slim-bookworm@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64 AS runtime
# The day's security updates (ADR 0012, item 11): CI passes today's date, so a cached layer
# never keeps Debian's fixes out for more than a day. A changed ARG is a cache miss for the
# RUN that uses it; locally it stays "none" and Compose builds without a shared cache.
ARG SECURITY_UPDATES=none
RUN echo "security updates: ${SECURITY_UPDATES}" \
 && apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get upgrade --yes --no-install-recommends \
 && python -m pip uninstall --yes --quiet pip \
 && rm -rf /usr/local/lib/python3.12/ensurepip /var/lib/apt/lists/* /var/cache/apt/* /root/.cache \
 && useradd --uid 10001 --no-create-home --shell /usr/sbin/nologin app

FROM scratch
COPY --from=runtime / /
# What the python image set, and an empty image does not have (not PYTHON_VERSION: nothing
# reads it, and Dependabot would bump the FROM tags and leave it stale).
ENV PATH=/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin LANG=C.UTF-8
WORKDIR /app
COPY --from=deps /app/.venv /app/.venv
COPY --from=build /project/ /app/.venv/lib/python3.12/site-packages/
COPY alembic.ini ./
COPY migrations ./migrations
ENV PATH=/app/.venv/bin:$PATH PYTHONUNBUFFERED=1
USER 10001
EXPOSE 8083
# Migrates (advisory-locked), then serves; SIGTERM reaches python directly.
ENTRYPOINT ["python", "-m", "orders.main"]
