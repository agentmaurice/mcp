#!/bin/sh
set -eu
exec /app/start.sh -transport stdio "$@"
