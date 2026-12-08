#!/usr/bin/env bash
#
# Stop the compose cluster (README.md).
#
#     ./down.sh            the containers; .tmp stays, so ./up.sh brings the
#                          same cluster back with its data
#     ./down.sh --purge    and throw .tmp away: the metadata, the SQLite trees,
#                          and with them every object
#
# Stopping the tbsim containers is what unmounts the disks: tbsim serves until
# the kernel says there is nothing left to serve, logs how many blocks it had
# to keep for real, and exits. Nothing here wants sudo -- .tmp holds files the
# root container wrote, and the purge removes them from inside a container.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$HERE/.tmp"
NODES=(node1 node2 node3 node4)

purge=false
case "${1:-}" in
	--purge) purge=true ;;
	"") ;;
	*)
		echo "usage: ./down.sh [--purge]" >&2
		exit 2
		;;
esac

echo "stopping the containers"
docker compose --project-directory "$HERE" --env-file config.env down

# A mount left behind means a tbsim container was killed rather than stopped.
# Its FUSE connection is dead and the directory answers ENOTCONN until it goes.
for node in "${NODES[@]}"; do
	if mountpoint -q "$TMP/$node/data" 2>/dev/null; then
		echo "$node: a mount is still there; clearing it"
		fusermount3 -u "$TMP/$node/data" 2>/dev/null ||
			echo "$node: could not unmount $TMP/$node/data -- it was made by root, so: sudo umount $TMP/$node/data" >&2
	fi
done

if $purge; then
	echo "removing $TMP"
	# tbsim ran as root, so its SQLite trees are root's. Remove them as root,
	# in a container, rather than asking for sudo.
	docker run --rm --network none \
		-v "$TMP:/purge" \
		alpine:3.22 sh -c 'rm -rf /purge/..?* /purge/.[!.]* /purge/*' ||
		echo "could not empty $TMP" >&2
	rmdir "$TMP" 2>/dev/null || true
fi

echo "down."
