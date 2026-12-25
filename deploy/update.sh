#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
[ -z "$(git status --porcelain)" ] || { echo 'Checkout has uncommitted changes; refusing to deploy.' >&2; exit 1; }
[ "$(git branch --show-current)" = main ] || { echo 'Checkout must be on main.' >&2; exit 1; }
git fetch origin main
git merge --ff-only origin/main
set -a
. "${HEALTH_CONFIG:-/home/hermes/private-health-data/deploy.env}"
set +a
: "${HEALTH_DATA_DIR:?}" "${HEALTH_HOSTED_URL:?}"
docker compose build
./deploy/backup.sh
docker compose up -d --remove-orphans
docker compose ps
