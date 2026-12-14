#!/usr/bin/env bash
# After `make up`: every running container must run the image its name points to now, and a
# sidecar that shares a service's network namespace must share the namespace of the service's
# running container, not of one that was replaced. A container left on an older build (as
# catalog was on 2026-12-11 and 2026-12-14) or in a replaced container's namespace (as
# catalog-sidecar was after `up catalog`) fails the check and is named, with the command that
# fixes it (ADR 0012, item 10).
set -euo pipefail
cd "$(dirname "$0")/.."

# What an image holds: its layers and its config. Not its id, which changes on every build
# even when nothing else does (BuildKit's provenance attestation gets a new timestamp).
# An image that cannot be read (removed, or not found by that id) counts as different.
content() {
  local out
  out=$(docker image inspect --format '{{json .RootFS.Layers}}{{json .Config}}' "$1" 2>/dev/null) \
    || { echo "unreadable:$1"; return 0; }
  printf '%s' "$out" | shasum | cut -c1-12
}

stale=()
for service in $(docker compose ps --services); do
  for container in $(docker compose ps -q "$service"); do
    ref=$(docker inspect --format '{{.Config.Image}}' "$container")
    running=$(content "$(docker inspect --format '{{.Image}}' "$container")")
    current=$(content "$ref")
    if [ "$running" != "$current" ]; then
      stale+=("$service")
      echo "stale: $service runs an older build of $ref ($running, now $current)" >&2
    fi
    mode=$(docker inspect --format '{{.HostConfig.NetworkMode}}' "$container")
    if [[ "$mode" == container:* ]]; then
      owner=${mode#container:}
      if [ "$(docker inspect --format '{{.State.Running}}' "$owner" 2>/dev/null || true)" != true ]; then
        stale+=("$service")
        echo "stale: $service shares the network of ${owner:0:12}, which no longer runs" >&2
      fi
    fi
  done
done

if [ ${#stale[@]} -gt 0 ]; then
  echo "fix: docker compose up -d --force-recreate --wait ${stale[*]}" >&2
  exit 1
fi
echo "every running container runs its current image"
