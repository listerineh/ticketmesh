#!/usr/bin/env bash
# Scans what we ship (ADR 0012, item 7): the Dockerfiles for misconfigurations, then each image
# Compose builds for vulnerabilities, failing on HIGH or CRITICAL ones that have a fix. Writes a
# CycloneDX SBOM per image to $SBOM_DIR (default sbom/). Run after the images are built (make up).
# Trivy has no Compose scanner; the Compose file's least-privilege settings are checked by review.
set -uo pipefail
out=${SBOM_DIR:-sbom}
mkdir -p "$out"
status=0

echo "== Dockerfiles"
trivy config --quiet --misconfig-scanners dockerfile --skip-dirs '**/.venv' --skip-dirs '**/node_modules' \
  --severity HIGH,CRITICAL --exit-code 1 . || status=1

for image in $(docker compose config --images | grep '^ticketmesh-' | sort -u); do
  echo "== $image"
  trivy image --quiet --scanners vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 "$image" || status=1
  trivy image --quiet --scanners vuln --format cyclonedx --output "$out/${image%%:*}.cdx.json" "$image" || status=1
done

[ "$status" -eq 0 ] && echo "no fixable HIGH or CRITICAL finding"
exit "$status"
