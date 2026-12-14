# syntax=docker/dockerfile:1
FROM node:22.13.1-bookworm-slim AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund
COPY tsconfig.json tsconfig.build.json ./
COPY src ./src
RUN npm run build

FROM node:22.13.1-bookworm-slim AS prod-deps
WORKDIR /app
COPY package.json package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --omit=dev --no-audit --no-fund

# Distroless: no shell, no package manager; node runs as PID 1 and receives
# SIGTERM directly, so the drain handler in server.ts runs.
FROM gcr.io/distroless/nodejs22-debian12:nonroot
WORKDIR /app
ENV NODE_ENV=production
COPY --from=prod-deps /app/node_modules ./node_modules
COPY --from=build /app/dist ./dist
COPY package.json ./
USER nonroot:nonroot
EXPOSE 3001
# --import loads the OpenTelemetry SDK before any instrumented module.
CMD ["--import", "./dist/telemetry.js", "dist/server.js"]
