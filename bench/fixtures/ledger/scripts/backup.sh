#!/bin/sh
# Copy the ledger data somewhere safe.
SRC="$(dirname "$0")/../data/entries.csv"
DEST="${LEDGER_BACKUP_DIR:-/var/backups/ledger}"
mkdir -p "$DEST" && cp "$SRC" "$DEST/entries-$(date +%Y%m%d).csv"
