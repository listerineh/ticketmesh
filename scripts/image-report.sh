#!/usr/bin/env bash
# The container images' baseline (ADR 0012, item 1): each image's size, compressed size and
# layer count, and how long the stack takes to build cold, warm with nothing changed, and warm
# after a one-line change in one Go, one Node and one Python service. Run it before and after
# each task of the images slice and paste its output into docs/verified-facts.md.
#
#   scripts/image-report.sh            # everything (the cold build takes the longest)
#   scripts/image-report.sh --no-cold  # skip the cold build
#
# "Cold" is `docker compose build --no-cache`: every step runs again, but base images already
# pulled stay on the machine (removing them would touch images other projects use). The
# one-change probes add a temporary file to a service's source and remove it on exit.
set -euo pipefail
cd "$(dirname "$0")/.."

cold=1
for arg in "$@"; do
  case "$arg" in
    --no-cold) cold=0 ;;
    *) echo "unknown option: $arg" >&2; exit 2 ;;
  esac
done

now() { python3 -c 'import time; print(f"{time.time():.3f}")'; }
elapsed() { python3 -c "print(f'{$2 - $1:.1f}')"; }

# Builds quietly and prints how many seconds it took.
timed_build() {
  local start end
  start=$(now)
  docker compose build --quiet "$@" >/dev/null
  end=$(now)
  elapsed "$start" "$end"
}

probes=(gateway/cmd/gateway/zz_image_report.go catalog/src/zz-image-report.ts orders/src/orders/zz_image_report.py)
cleanup() { rm -f "${probes[@]}"; }
trap cleanup EXIT

echo "# ticketmesh image report, $(date -u +%Y-%m-%dT%H:%MZ), commit $(git rev-parse --short HEAD)$(git diff --quiet || echo ' (uncommitted changes)')"
echo "docker $(docker version --format '{{.Server.Version}}'), compose $(docker compose version --short), $(uname -sm)"
echo

echo "## Build times (seconds)"
if [ "$cold" = 1 ]; then
  echo "- cold (--no-cache, base images already pulled): $(timed_build --no-cache)"
else
  echo "- cold: skipped (--no-cold)"
fi
echo "- warm, nothing changed: $(timed_build)"

stamp=$(date +%s)
printf 'package main\n\n// image-report probe %s\n' "$stamp" >"${probes[0]}"
echo "- one Go file changed (gateway): $(timed_build gateway)"
printf 'export {};\n// image-report probe %s\n' "$stamp" >"${probes[1]}"
echo "- one TypeScript file changed (catalog): $(timed_build catalog)"
printf '# image-report probe %s\n' "$stamp" >"${probes[2]}"
echo "- one Python file changed (orders): $(timed_build orders)"
cleanup
# Back to the committed sources, so the images left behind are the real ones.
docker compose build --quiet gateway catalog orders >/dev/null
echo

echo "## Images"
echo "| Image | Size (MB) | Compressed, gzip (MB) | Layers | Same image as |"
echo "| --- | ---: | ---: | ---: | --- |"
seen=""
for image in $(docker compose config --images | grep '^ticketmesh-' | sort -u); do
  id=$(docker image inspect --format '{{.Id}}' "$image")
  first=$(printf '%s\n' "$seen" | awk -v id="$id" '$1 == id { print $2; exit }')
  if [ -n "$first" ]; then
    echo "| $image | | | | $first |"
    continue
  fi
  seen="$seen"$'\n'"$id $image"
  size=$(docker image inspect --format '{{.Size}}' "$image")
  layers=$(docker image inspect --format '{{len .RootFS.Layers}}' "$image")
  packed=$(docker save "$image" | gzip -c | wc -c | tr -d ' ')
  echo "| $image | $(python3 -c "print(f'{$size / 1e6:.1f}')") | $(python3 -c "print(f'{$packed / 1e6:.1f}')") | $layers | |"
done
