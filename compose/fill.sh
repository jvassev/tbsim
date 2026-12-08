#!/usr/bin/env bash
#
# tbfill against the compose cluster (README.md): objects
# whose blocks cost nothing, through the real S3 API, into the stack's bucket.
#
# Every argument is tbfill's own, passed through. The two always worth giving
# are how many objects and how big each one is:
#
#     ./fill.sh -objects 100 -size 64MiB
#     ./fill.sh -objects 100 -size 1GiB -verify        read every one back
#     ./fill.sh -objects 10000 -size 64MiB -parallel 32    a long one
#     ./fill.sh -objects 100 -size 64MiB -from 100      carry on, no seed twice
#
# -block-size is the one argument this script fixes, from config.env, which is
# where garage.toml's block_size is kept in step. They must agree, or a block
# lands across two of an object's pieces and is not the bytes its seed makes.
# Everything else is tbfill's: see ../README.md.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# tbsim itself, which this bench is a directory of.
TBSIM="$(cd "$HERE/.." && pwd)"

# shellcheck source=config.env
set -a && . "$HERE/config.env" && set +a

TBFILL="$TBSIM/bin/tbfill"
if [ ! -x "$TBFILL" ]; then
	make -C "$TBSIM" build
fi

export AWS_ACCESS_KEY_ID="$TBSIM_ACCESS_KEY"
export AWS_SECRET_ACCESS_KEY="$TBSIM_SECRET_KEY"

# Through the proxy, over all four nodes, as a client should. A single node is
# 127.0.0.1:20371, 20555, 20542 or 20543, for when it matters which answered.
exec "$TBFILL" \
	-endpoint 127.0.0.1:20213 \
	-insecure \
	-bucket "$TBSIM_BUCKET" \
	-block-size "$TBSIM_BLOCK_SIZE" \
	"$@"
