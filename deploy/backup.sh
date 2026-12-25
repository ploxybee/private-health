#!/bin/sh
set -eu
umask 077
DATA_DIR=${HEALTH_DATA_DIR:-/home/hermes/private-health-data}
DB="$DATA_DIR/health.db"
BACKUPS="$DATA_DIR/backups"
[ -f "$DB" ] || { echo 'Database does not exist; skipping backup.'; exit 0; }
mkdir -p "$BACKUPS"
tmp=$(mktemp "$BACKUPS/.backup.XXXXXXXX")
trap 'rm -f "$tmp"' EXIT HUP INT TERM
sqlite3 "$DB" ".backup '$tmp'"
[ "$(sqlite3 "$tmp" 'PRAGMA integrity_check;')" = ok ] || { echo 'Backup integrity check failed' >&2; exit 1; }
name="health-$(TZ=Asia/Singapore date +%Y-%m-%d).db"
mv -f "$tmp" "$BACKUPS/$name"
# Keep the seven newest daily snapshots, including after missed or repeated days.
ls -1 "$BACKUPS"/health-????-??-??.db | sort -r | tail -n +8 | while IFS= read -r old; do rm -f -- "$old"; done
