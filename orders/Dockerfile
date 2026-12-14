# syntax=docker/dockerfile:1
FROM python:3.12.11-slim-bookworm AS deps
COPY --from=ghcr.io/astral-sh/uv:0.13.1 /uv /usr/local/bin/uv
WORKDIR /app
# uv's cache lives in a cache mount, so packages are copied (not linked) into the venv.
ENV UV_COMPILE_BYTECODE=1 UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=never
# Dependencies only, exactly as locked: this stage changes only with uv.lock.
COPY pyproject.toml uv.lock ./
RUN --mount=type=cache,target=/root/.cache/uv uv sync --frozen --no-dev --no-install-project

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

FROM python:3.12.11-slim-bookworm
RUN useradd --uid 10001 --no-create-home --shell /usr/sbin/nologin orders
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
