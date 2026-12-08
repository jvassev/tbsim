#!/usr/bin/env bash
#
# Start the four-node Garage cluster with a tbsim disk under each node, and
# bring it to a state something can be put into: a layout, a key, a bucket.
# README.md says what it builds and why.
#
# Idempotent. A layout that is already applied is not staged again, and the key
# and the bucket are made only if they are missing. Run it as often as you like.
#
#     ./up.sh                      start, or finish starting
#     ./up.sh --capacity 2TiB      ... each node claiming 2 TiB, not config.env's
#     ./down.sh                    stop, keeping .tmp
#     ./down.sh --purge            stop and throw the 100 TiB away
#
# The capacity is in the cluster layout from the first apply, so changing it
# later wants `./down.sh --purge` first: a second run with another --capacity
# moves what tbsim claims and leaves the layout where it was.
#
# Nothing here wants sudo. tbsim mounts inside its own container, which is given
# /dev/fuse and CAP_SYS_ADMIN, and the mount reaches the host by propagation.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# tbsim itself, which this bench is a directory of.
TBSIM="$(cd "$HERE/.." && pwd)"
TMP="$HERE/.tmp"
NODES=(node1 node2 node3 node4)

# Every value the stack is built from, and the only place any of them is
# written. compose.yaml names them without a fallback, so this has to be read
# before anything is started.
# shellcheck source=config.env
set -a && . "$HERE/config.env" && set +a

for required in TBSIM_CAPACITY TBSIM_BLOCK_SIZE TBSIM_BUCKET TBSIM_ACCESS_KEY; do
	if [ -z "${!required:-}" ]; then
		echo "up.sh: config.env sets no $required" >&2
		exit 1
	fi
done

# Only the binary spellings, for every size this stack is given. Garage reads
# T and TB as powers of ten, while tbsim reads a bare T as 1024-based -- so `2T` is two
# different sizes in one stack, 10 % apart. KiB, MiB, GiB and TiB are the forms
# both read the same way, and the only ones taken here.
size_or_die() {
	if [[ ! $2 =~ ^[0-9]+(KiB|MiB|GiB|TiB)$ ]]; then
		echo "up.sh: $1 is '$2': it has to be a binary size, as 1MiB, 500GiB or 100TiB -- not TB, and not a bare T" >&2
		exit 1
	fi
}

# The block size, which garage.toml carries a second time because Garage cannot
# read it from the environment -- only its secrets and its log settings come
# from there. A disagreement would be silent and expensive: a block that lands
# across two of tbfill's pieces is the bytes of no seed at all, and is kept for
# real.
size_or_die TBSIM_BLOCK_SIZE "$TBSIM_BLOCK_SIZE"

# What each tbsim mount claims, and what the layout gives each node: config.env
# has it, and --capacity moves it for one run. One value, because the two have
# to agree, in one of the spellings above, because those are the ones they read
# alike.
CAPACITY="$TBSIM_CAPACITY"
while [ $# -gt 0 ]; do
	case $1 in
	--capacity)
		if [ $# -lt 2 ]; then
			echo "up.sh: --capacity wants a size, such as 2TiB" >&2
			exit 1
		fi
		CAPACITY="$2"
		shift 2
		;;
	--capacity=*)
		CAPACITY="${1#--capacity=}"
		shift
		;;
	*)
		echo "up.sh: '$1' is not an argument of mine; only --capacity <size>" >&2
		exit 1
		;;
	esac
done

size_or_die "the capacity" "$CAPACITY"
export TBSIM_CAPACITY="$CAPACITY"

compose() { docker compose --project-directory "$HERE" --env-file config.env "$@"; }
# Garage's own CLI, in node1, over RPC. The image has no shell, so this is
# exec of the binary and nothing else.
garage() { compose exec -T node1 /garage -c /etc/garage.toml "$@"; }

# ---- the binaries ----

# tbsim is built into its image, from the source one level up (its Dockerfile).
# Cached unless tbsim changed, and when it did change the new image makes
# compose replace the tbsim containers -- which the nodes survive, see below.
echo "building the tbsim image"
compose build tbsim1

# tbfill is the client and runs on this machine, so it is built here.
if [ ! -x "$TBSIM/bin/tbfill" ]; then
	make -C "$TBSIM" build
fi

# ---- the directories and the identities ----

# Where the conf service writes the rendered garage.toml, which every node then
# binds. Made here so that docker does not make it, as root.
mkdir -p "$TMP/conf"

for node in "${NODES[@]}"; do
	# data is where the mount lands, state is tbsim's SQLite tree, meta is
	# Garage's own metadata -- a real directory on a real disk, as on a host.
	mkdir -p "$TMP/$node/meta" "$TMP/$node/data" "$TMP/$node/state"

	# The node's identity, from node-keys/, in the shape Garage reads: the
	# 64-byte secret and the 32-byte public key, binary. garage.toml's
	# bootstrap_peers already names the IDs these make.
	xxd -r -p < "$HERE/node-keys/$node.key" > "$TMP/$node/meta/node_key"
	chmod 600 "$TMP/$node/meta/node_key"
	xxd -r -p < "$HERE/node-keys/$node.pub" > "$TMP/$node/meta/node_key.pub"
done

# ---- the cluster ----

# The tbsim containers come up first and the nodes wait for their mounts:
# compose.yaml says so, and --wait holds until every health check passes.
echo "starting the containers"
TBSIM_UID="$(id -u)"
TBSIM_GID="$(id -g)"
export TBSIM_UID TBSIM_GID
# The disks first, so a node never binds a directory with no mount on it.
compose up -d --wait tbsim1 tbsim2 tbsim3 tbsim4
compose up -d --wait

# A node binds its disk once, when it starts: mount propagation cannot help,
# because it binds a mount and not a path, so a tbsim replaced since then
# leaves the node holding a dead FUSE connection. Garage then fails every block
# write with `Socket not connected (os error 107)` and reports it as a lost
# quorum, while objects under 3072 bytes keep working because they are inline.
# `restart: true` in compose.yaml covers the ordinary run; this covers a tbsim
# restarted by hand, and says so when it does.
for node in "${NODES[@]}"; do
	host_dev="$(awk -v path="$TMP/$node/data" '$5 == path { dev = $3 } END { print dev }' /proc/self/mountinfo)"
	if [ -z "$host_dev" ]; then
		echo "$node: no tbsim mount on $TMP/$node/data" >&2
		exit 1
	fi

	pid="$(docker inspect -f '{{.State.Pid}}' "$(compose ps -q "$node")")"
	node_dev="$(awk '$5 == "/data/d1" { dev = $3 } END { print dev }' "/proc/$pid/mountinfo")"
	if [ "$host_dev" != "$node_dev" ]; then
		echo "$node: its disk was replaced under it ($node_dev is now $host_dev); restarting"
		compose restart "$node"
	fi
done

# A node reads garage.toml once, when it starts, so a value changed in
# config.env since then is rendered but not in effect. For the block size that
# is the expensive one: Garage would go on cutting at the old size while tbfill
# seeded pieces of the new, and every block would be stored for real. The stamp
# is what the running nodes were started with.
stamp="$TMP/conf/garage.toml.stamp"
if [ ! -f "$stamp" ]; then
	cp "$TMP/conf/garage.toml" "$stamp"
elif ! cmp -s "$TMP/conf/garage.toml" "$stamp"; then
	echo "garage.toml was rendered anew; restarting the nodes to read it"
	compose restart "${NODES[@]}"
	cp "$TMP/conf/garage.toml" "$stamp"
fi

# ---- the layout ----

# One zone per node, so the three copies of every block are on three nodes.
# Four zones and a replication
# factor of 3, so each of the 256 partitions gets its own three of the four
# nodes, and none of them holds every block.
if garage layout show | grep -q "No nodes currently have a role"; then
	echo "assigning the layout"
	zone=0
	for node in "${NODES[@]}"; do
		zone=$((zone + 1))
		id="$(cat "$HERE/node-keys/$node.pub")"
		# The ID first, and --tag=: `--tag` takes a list, so a tag followed by
		# the ID eats the ID and Garage says it was given no node.
		garage layout assign "$id" -z "z$zone" -c "$CAPACITY" --tag="$node"
	done

	# The version to apply is the one Garage's own preview tells us to use.
	version="$(garage layout show | sed -n 's/.*layout apply --version \([0-9]*\).*/\1/p' | head -n 1)"
	if [ -z "$version" ]; then
		echo "Garage staged no change to apply -- see: ./garage.sh layout show" >&2
		exit 1
	fi
	garage layout apply --version "$version"
else
	echo "layout already applied"
fi

# ---- the key and the bucket ----

if garage key list | grep -q "$TBSIM_ACCESS_KEY"; then
	echo "key already imported"
else
	echo "importing the key"
	garage key import "$TBSIM_ACCESS_KEY" "$TBSIM_SECRET_KEY" -n tbsim --yes
fi

if garage bucket list | grep -qw "$TBSIM_BUCKET"; then
	echo "bucket already there"
else
	echo "creating the bucket"
	garage bucket create "$TBSIM_BUCKET"
fi
garage bucket allow --read --write --key "$TBSIM_ACCESS_KEY" "$TBSIM_BUCKET" > /dev/null

# ---- what it is ----

cat <<MSG

up.

  S3             http://localhost:20213   over all four nodes, through Caddy
  admin API      http://localhost:20960   through Caddy, on node1
  admin token    $GARAGE_ADMIN_TOKEN

  bucket         $TBSIM_BUCKET
  key            $TBSIM_ACCESS_KEY

  one node at a time, when it matters which answered:
    S3           20371 node1, 20555 node2, 20542 node3, 20543 node4
    admin        20617 node1, 20760 node2, 20035 node3, 20036 node4

  ./status.sh                   what it holds, and what that really costs
  ./fill.sh -objects 100 -size 64MiB            100 objects in, and keep none
  ./fill.sh -objects 100 -size 64MiB -verify    the same, read back, compared
  ./garage.sh status            the cluster, as Garage sees it

MSG
