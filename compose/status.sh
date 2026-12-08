#!/usr/bin/env bash
#
# What the bench is doing, on one screen: the containers, the cluster, what it
# holds, and what holding it really costs on this disk
# (README.md).
#
#     ./status.sh
#
# It only reads. Two things in it are the reason the stack exists: `copies` in
# the `stored` section, which is how many times the cluster keeps every block
# and on which nodes, and the `disk` section, which is what remembering them
# costs on the one real disk under all of it.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TMP="$HERE/.tmp"
NODES=(node1 node2 node3 node4)
# garage.toml's replication_factor. Three copies over four nodes, so no node
# holds every block and `copies` below is what checks it.
REPLICAS=3

# shellcheck source=config.env
set -a && . "$HERE/config.env" && set +a

compose() { docker compose --project-directory "$HERE" --env-file config.env "$@"; }
# Garage's own CLI in node1, as garage.sh does it. Quiet: it logs its RPC
# handshake to stderr on every call, which says nothing here.
garage() { compose exec -T node1 /garage -c /etc/garage.toml "$@" 2>/dev/null; }

# iec-i, so a number says GiB and not GB: the two differ by 7 % at this size,
# and every other number here is binary.
human() { numfmt --to=iec-i --suffix=B --format='%.1f' "$1"; }

# config.env's block size as a number, for the block counts below. Strip the
# trailing B: numfmt --from=iec-i wants 2Mi, not 2MiB.
block_bytes="$(numfmt --from=iec-i "${TBSIM_BLOCK_SIZE%B}")"

field() { sed -n "s/.*$1[^0-9]*\([0-9][0-9]*\).*/\1/p" | head -1; }

# ---- the containers ----

echo "== containers =="
if [ -z "$(compose ps -a -q 2>/dev/null)" ]; then
	echo "  none. The stack is down: ./up.sh starts it"
else
	compose ps -a --format '{{.Service}}|{{.Status}}' |
		sort |
		awk -F'|' '{ printf "  %-10s %s\n", $1, $2 }'
fi

# Everything below wants a node to ask. Without one there is still the disk to
# report, because `./down.sh` on its own keeps .tmp and what it cost.
node_up="$(compose ps -q node1 2>/dev/null || true)"

# ---- the cluster ----

if [ -n "$node_up" ]; then
	echo
	echo "== cluster =="
	garage status | sed 's/^/  /'
fi

# ---- what it holds ----

blocks=""
if [ -n "$node_up" ]; then
	echo
	echo "== stored =="

	# Through the admin API, not the CLI: `bucket info` prints human sizes
	# only (`6.7 GB (6.2 GiB)`) and the ratio below wants bytes. 20960 is the
	# stack's admin port, fixed like everything else here.
	bucket="$(curl -s -H "Authorization: Bearer $GARAGE_ADMIN_TOKEN" \
		"http://localhost:20960/v2/GetBucketInfo?globalAlias=$TBSIM_BUCKET" |
		tr ',' '\n' || true)"
	objects="$(printf '%s\n' "$bucket" | field '"objects":')"
	claimed="$(printf '%s\n' "$bucket" | field '"bytes":')"

	# The resync state, from node1's view. `./garage.sh stats -a` has every
	# node's.
	stats="$(garage stats || true)"
	queue="$(printf '%s\n' "$stats" | field 'resync queue length:')"
	errors="$(printf '%s\n' "$stats" | field 'blocks with resync errors:')"

	# How many blocks each node actually holds, asked of each node, because
	# with four nodes and three copies none of them holds all of them: every
	# partition has its own three of the four, so a node holds about three
	# quarters. Summed, this is the number of copies the cluster keeps, and
	# dividing it by the distinct blocks is what shows the replication factor.
	copies=0
	counted=0
	per_node=""
	for node in "${NODES[@]}"; do
		rc=""
		if [ -n "$(compose ps -q "$node" 2>/dev/null)" ]; then
			rc="$(compose exec -T "$node" /garage -c /etc/garage.toml stats 2>/dev/null | field 'number of RC entries:')"
		fi
		if [ -z "$rc" ]; then
			rc="?"
		else
			copies=$((copies + rc))
			counted=$((counted + 1))
		fi
		per_node="$per_node  $node $rc"
	done

	size="?"
	if [ -n "$claimed" ]; then
		size="$(human "$claimed")"
	fi

	# The distinct blocks, from the bytes stored: what one copy is cut into.
	# Objects under 3072 bytes are inline and make none, which nothing this
	# bench writes is.
	distinct=0
	if [ -n "$claimed" ]; then
		distinct=$((claimed / block_bytes))
	fi

	printf "  %-12s %s\n" objects "${objects:-?}"
	printf "  %-12s %-10s %s\n" size "$size" "one logical copy, as a client sees it"
	printf "  %-12s %-10s %s\n" blocks "$distinct" "distinct, at a block_size of $TBSIM_BLOCK_SIZE"
	if [ "$distinct" -gt 0 ]; then
		awk -v c="$copies" -v d="$distinct" -v n="${#NODES[@]}" 'BEGIN { printf "  %-12s %-10s %s\n", "copies", c, sprintf("%.2f per block, over %d nodes", c / d, n) }'
	else
		printf "  %-12s %s\n" copies "$copies"
	fi
	printf "  %-12s %s\n" "" "${per_node# }"
	printf "  %-12s %s\n" resync "queue ${queue:-?}, errors ${errors:-?}"

	# A node's own blocks, which is what its metadata below is the cost of.
	blocks=0
	if [ "$counted" -gt 0 ]; then
		blocks=$((copies / counted))
	fi
fi

# ---- what it costs ----

echo
if [ ! -d "$TMP" ]; then
	echo "== disk =="
	echo "  no .tmp: nothing has been started here yet"
	exit 0
fi

# --one-file-system is not a nicety. Without it du walks into the tbsim mounts
# and believes what they say, so it reports the 100 TiB as real.
bytes_of() { du -s --one-file-system --block-size=1 "$1" 2>/dev/null | cut -f1; }

# Two costs, kept apart because only one of them is real outside this bench:
# Garage's LMDB, which a cluster on a disk pays as well, and tbsim's rows,
# which exist because the disk here does not. Each is summed over the nodes and
# divided by how many there are, rather than one node's being read: they hold
# about the same number of blocks each and differ only in how LMDB happened to
# allocate pages.
nodes="${#NODES[@]}"
meta_all=0
rows_all=0
for node in "${NODES[@]}"; do
	meta_all=$((meta_all + $(bytes_of "$TMP/$node/meta")))
	rows_all=$((rows_all + $(bytes_of "$TMP/$node/state")))
done
total_all="$(bytes_of "$TMP")"
meta_node=$((meta_all / nodes))

# Every number says which scope it is in, in the header.
printf "== disk ==%17s %12s\n" "a node" "all $nodes"
printf "  %-12s %12s %12s   %s\n" "garage meta" "$(human "$meta_node")" "$(human "$meta_all")" "LMDB: what a real cluster pays too"
printf "  %-12s %12s %12s   %s\n" "tbsim rows" "$(human $((rows_all / nodes)))" "$(human "$rows_all")" "the bench's own, not paid in production"
printf "  %-12s %12s %12s   %s\n" "total" "$(human $((total_all / nodes)))" "$(human "$total_all")" "what .tmp holds"

# What a node's metadata costs against what that node holds -- its own blocks,
# not the cluster's logical size, because with four nodes and three copies
# those are not the same number. That is the pair a storage host would have:
# what it serves, over what it spends remembering it.
if [ -n "${blocks:-}" ] && [ "$blocks" -gt 0 ] && [ "$meta_node" -gt 0 ]; then
	node_bytes=$((blocks * block_bytes))
	awk -v c="$node_bytes" -v m="$meta_node" -v b="$blocks" 'BEGIN { printf "  %-12s %-10s %s\n", "ratio", sprintf("1 : %.0f", c / m), sprintf("a node\47s metadata against the %d blocks it holds", b) }'
	awk -v m="$meta_node" -v b="$blocks" -v bs="$TBSIM_BLOCK_SIZE" 'BEGIN { printf "  %-12s %-10s %s\n", "per block", sprintf("%.1fKiB", m / b / 1024), "a node\47s Garage metadata per block, at a block_size of " bs }'
fi

# What a node believes its disk is, which is tbsim answering statfs. Only
# while the mounts are there: without them this is the real filesystem, and
# saying so would be a lie.
for node in "${NODES[@]}"; do
	if awk -v p="$TMP/$node/data" '$5 == p { found = 1 } END { exit !found }' /proc/self/mountinfo; then
		printf "  %-12s %s\n" "$node" "$(df -h --output=size,used,avail "$TMP/$node/data" | tail -1 | awk '{ printf "%s claimed, %s used, %s free", $1, $2, $3 }') (tbsim answering statfs)"
	fi
done
