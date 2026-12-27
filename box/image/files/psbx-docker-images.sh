#!/bin/bash
# Loads the images pre-baked into /opt/psbx/docker-images into this box's Docker.
# Why this step exists: at boot /var/lib/docker is bound to a fresh instance-store NVMe, which hides the copy pulled
# while baking the image. The tars live in /opt (not remounted) and are loaded back after boot.
# Images already present are skipped (boxes started from a snapshot need not load them again).
set -euo pipefail
exec >> /var/log/psbx-docker-images.log 2>&1
echo "== $(date -u +%FT%TZ) psbx-docker-images"
shopt -s nullglob
for tar in /opt/psbx/docker-images/*.tar; do
  ref=$(basename "$tar" .tar | sed 's|__|:|; s|--|/|g')
  if docker image inspect "$ref" >/dev/null 2>&1; then
    echo "already loaded: $ref"
    continue
  fi
  echo "loading $ref"
  docker load -i "$tar"
done
echo "done"
