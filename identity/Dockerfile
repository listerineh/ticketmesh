# syntax=docker/dockerfile:1
# One image, two binaries: /auth and /sidecar. Compose picks one per service.
FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/auth ./cmd/auth \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/sidecar ./cmd/sidecar \
 && mkdir -p /out/keys

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/auth /out/sidecar /
# Owned by nonroot so a named volume mounted here starts writable for keygen.
COPY --from=build --chown=65532:65532 /out/keys /keys
USER nonroot:nonroot
ENTRYPOINT ["/auth"]
