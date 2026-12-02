#!/bin/sh
# Back up the data directory into a dated tarball.
set -e
KEEP_DAYS=7
SRC=${SRC:-./data}
DEST=${DEST:-/tmp/backups}
mkdir -p "$DEST"
stamp=$(date +%Y%m%d)
tar czf "$DEST/data-$stamp.tgz" "$SRC"
find "$DEST" -name 'data-*.tgz' -mtime +$KEEP_DAYS -delete
echo "backup written to $DEST/data-$stamp.tgz"
