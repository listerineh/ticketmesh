#!/usr/bin/env bash
# After `make up`: every running container must run the image its name points to now, and a
# sidecar that shares a service's network namespace must share the namespace of the service's
# running container, not of one that was replaced. A container left on an older build (as
# catalog was on 2026-12-11 and 2026-12-14) or in a replaced container's namespace (as
# catalog-sidecar was after `up catalog`) fails the check and is named, with the command that
# fixes it (ADR 0012, item 10).
set -euo pipefail
cd "$(dirname "$0")/.."

stale=()
for service in $(docker compose ps --services); do
  for container in $(docker compose ps -q "$service"); do
    ref=$(docker inspect --format '{{.Config.Image}}' "$container")
    running=$(docker inspect --format '{{.Image}}' "$container")
    current=$(docker image inspect --format '{{.Id}}' "$ref" 2>/dev/null || echo missing)
    if [ "$running" != "$current" ]; then
      stale+=("$service")
      echo "stale: $service runs ${running:7:12}, but $ref is now ${current:7:12}" >&2
    fi
    mode=$(docker inspect --format '{{.HostConfig.NetworkMode}}' "$container")
    if [[ "$mode" == container:* ]]; then
      owner=${mode#container:}
      if [ "$(docker inspect --format '{{.State.Running}}' "$owner" 2>/dev/null || echo gone)" != true ]; then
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
