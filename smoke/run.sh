#!/bin/bash
# Smoke test of ParallelPreview on your own machine: builds the images, starts compose.yaml next to a stand-in for the
# AI provider (model.py), and walks a whole piece of work the way an AI and a person do (smoke.mjs): the adapter signs
# in, a draft, a box, a version handed over, the clone and the AI testers using it, a person circling and talking, the
# report back with the AI, a screen takeover. It runs as its own project on port 7474, beside a ParallelPreview you already have.
# Needs Docker and Node. Pictures go to $TMPDIR/parallelpreview-smoke/. KEEP=1 leaves it running.
set -euo pipefail
cd "$(dirname "$0")"
export OUT="${TMPDIR:-/tmp}/parallelpreview-smoke" PARALLELPREVIEW_PORT=7474 URL=http://localhost:7474
rm -rf "$OUT"; mkdir -p "$OUT"
for package in . ../adapter; do [ -d $package/node_modules ] || npm install --prefix $package --no-audit --no-fund --no-package-lock --silent; done
npx playwright install chromium >/dev/null

compose() { docker compose -p parallelpreview-smoke -f ../compose.yaml -f compose.yaml "$@"; }
clean() { docker ps -a --format '{{.Names}}' --filter network=parallelpreview-smoke-boxes --filter label=parallelpreview.box | xargs -r -I{} sh -c 'docker rm -f {} && docker volume rm {}-work' >/dev/null; compose down -v --remove-orphans >/dev/null 2>&1 || true; }
done_() { code=$?; [ $code = 0 ] || compose logs --no-color --tail 200 > "$OUT/compose.log" 2>&1 || true; [ "${KEEP:-}" = 1 ] || clean; exit $code; }
trap done_ EXIT
clean
compose up -d --build --quiet-pull > "$OUT/up.log" 2>&1 || { tail -30 "$OUT/up.log"; exit 1; }
TOKEN=$(compose exec -T server cat /data/secrets.json | node -p 'JSON.parse(require("fs").readFileSync(0, "utf8")).ownerToken')
export TOKEN
node smoke.mjs
