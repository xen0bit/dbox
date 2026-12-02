#!/bin/sh
# Deploy the service to the configured host.
set -e
HOST=$(python3 lib/config.py get deploy host)
PORT=$(python3 lib/config.py get deploy port)
if [ "$1" = "--dry-run" ]; then
  echo "would deploy to $HOST:$PORT"
  exit 0
fi
echo "deploying to $HOST:$PORT"
