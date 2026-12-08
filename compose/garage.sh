#!/usr/bin/env bash
#
# Garage's own CLI against the compose cluster, in node1
# (README.md):
#
#     ./garage.sh status
#     ./garage.sh layout show
#     ./garage.sh stats -a
#     ./garage.sh block list-errors
#     ./garage.sh worker list
#
# It runs in the container because that is where the RPC secret and the config
# file are, and because the image is the binary alone -- there is nothing on
# this machine to run.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# --env-file, because compose.yaml names its values with no fallback of its own
# and this script reads none of them itself.
exec docker compose --project-directory "$HERE" --env-file config.env exec -T node1 \
	/garage -c /etc/garage.toml "$@"
