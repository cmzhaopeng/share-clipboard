#!/usr/bin/env bash
# Daily snapshot of shared-clipboard data.
#  - clipboard.db: consistent online copy via SQLite's backup API (safe while the app runs)
#  - files/: hard links to the previous snapshot, or to the live file for what is new, so a
#    snapshot takes no space of its own. Stored files are never modified, only added and
#    deleted. (Links need DATA_DIR and BACKUP_ROOT on one file system; otherwise new files
#    are copied, and take up their space twice.)
# Snapshots older than KEEP_DAYS are removed. Run as the service user (see shared-clipboard-backup.service).
set -euo pipefail

DATA_DIR=${DATA_DIR:-/opt/shared-clipboard/data}
BACKUP_ROOT=${BACKUP_ROOT:-/var/backups/shared-clipboard}
KEEP_DAYS=${KEEP_DAYS:-14}

stamp=$(date +%Y%m%d-%H%M%S)
dest="$BACKUP_ROOT/$stamp"
latest="$BACKUP_ROOT/latest"

mkdir -p "$dest"
# A copy that failed, say for lack of space, must not go on taking up that space.
trap 'rm -rf "$dest"' ERR
chmod 700 "$BACKUP_ROOT" "$dest"

sqlite3 "$DATA_DIR/clipboard.db" ".backup '$dest/clipboard.db'"
if [[ "$(sqlite3 "$dest/clipboard.db" 'PRAGMA integrity_check;')" != "ok" ]]; then
  echo "integrity check failed for $dest/clipboard.db" >&2
  exit 1
fi

link_dest=(--link-dest="$DATA_DIR/files")
if [[ -d "$latest/files" ]]; then
  link_dest=(--link-dest="$(readlink -f "$latest")/files" "${link_dest[@]}")
fi
rsync -a --delete "${link_dest[@]}" "$DATA_DIR/files/" "$dest/files/"
trap - ERR

ln -sfn "$stamp" "$latest"
find "$BACKUP_ROOT" -mindepth 1 -maxdepth 1 -type d -name '20*' -mtime +"$KEEP_DAYS" -exec rm -rf {} +

echo "backup ok: $dest ($(du -sh "$dest" | cut -f1) apparent, $(ls "$BACKUP_ROOT" | grep -c '^20') snapshot(s) kept)"
