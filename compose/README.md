# A four-node Garage on this machine, each node holding 100 TiB

Four Garage nodes in docker compose, one zone each, three copies of every
block, behind one Caddy -- and under each node a [tbsim](../README.md) mount
that says it is 100 TiB and costs a few GB of SQLite rows. It exists to answer
the question tbsim was built for, without buying a disk:

> Does Garage behave when a node holds tens of millions of blocks?

```sh
./up.sh                         # start, or finish starting
./up.sh --capacity 2TiB         # ... each node claiming 2 TiB, not 100
./fill.sh -objects 100 -size 64MiB -verify   # in, read back, compared
./status.sh                     # what it holds, and what that really costs
./down.sh                       # stop; --purge throws the 100 TiB away
```

Contents:

- [What it is](#what-it-is)
- [Ports](#ports)
- [The proxy](#the-proxy)
- [The files](#the-files)
- [Static everything](#static-everything)
- [The disks](#the-disks)
- [What a full fill costs](#what-a-full-fill-costs)
- [What it does not tell you](#what-it-does-not-tell-you)
- [When something is wrong](#when-something-is-wrong)
- [What this is not](#what-this-is-not)

## What it is

| | |
| - | - |
| nodes | `node1`..`node4`, each its own zone `z1`..`z4` |
| replication | 3, `consistency_mode = "consistent"` -- three copies over four nodes, so each of the 256 partitions has its own three of the four and no node holds every block |
| each node's disk | one tbsim mount, 100 TiB, from its own container; `block_size` 2 MiB. Both are `config.env`'s |
| each node's metadata | a real directory on the real disk, LMDB, untouched by the simulator |
| usable | 400 TiB claimed, three copies of everything, so about 133 TiB of it; `config.env`, or `./up.sh --capacity <size>` for one run |
| in front | one Caddy: S3 round-robin over the four, the admin API on node1 |
| the network | `tbsim`, its own, nothing else on it; every hop plain HTTP, no TLS |
| the image | upstream's `dxflrs/garage:v2.6.0`, `GARAGE_IMAGE` to override |

The layout is one node per zone on purpose, so the three copies of every block
are on three different nodes.

## Ports

All published on `127.0.0.1` alone.

The front door:

| Port | |
| ---- | - |
| 20213 | **S3, over all four nodes** -- what a client should use |
| 20960 | the admin API, through Caddy, on node1 |

And one port per node, for when it matters which node answered:

| Port | | Port | |
| ---- | - | ---- | - |
| 20371 | node1 S3 | 20617 | node1 admin |
| 20555 | node2 S3 | 20760 | node2 admin |
| 20542 | node3 S3 | 20035 | node3 admin |
| 20543 | node4 S3 | 20036 | node4 admin |

Inside the `tbsim` network everything keeps Garage's own ports: 3900 S3, 3901
RPC, 3903 admin, and the proxy answers on 3900 and 3903 as well.

## The proxy

```
                     :20213  ->  proxy :3900  ->  node1 :3900
                                              ->  node2 :3900   round robin
                                              ->  node3 :3900
                                              ->  node4 :3900

                     :20960  ->  proxy :3903  ->  node1 :3903   pinned
```

- **S3 is round-robin over all four.** Every Garage node is a full S3
  endpoint and fetches what it does not hold from the others, so there is
  nothing to be clever about: one name, every node behind it. A node that refuses a
  connection is taken out for 10 s and the request is retried elsewhere, so a
  restart is not an error a client sees.
- **The admin API is pinned to node1, not balanced.** A layout change is
  staged and then applied on one node with the next version number; round
  robin would stage on one node and apply
  on another, which Garage refuses. Everything else the admin API does is
  cluster-wide anyway.
- **The client's Host header is passed through unchanged**, which SigV4 needs:
  the client signed the Host it sent and Garage checks the signature against the
  Host it received. No `root_domain` is set, so buckets are path-style.
- **No TLS.** Three containers on one machine, every published port on
  loopback; a certificate here would only be a certificate to click through.
  `auto_https off`, and the stack is plain HTTP end to end.
- **`/caddy-health` on 3903 is Caddy's own**, so the container's health check
  says Caddy is up rather than that the cluster has quorum -- which it does not,
  the first time, until `up.sh` has applied the layout.

## The files

| | |
| - | - |
| [`compose.yaml`](compose.yaml) | the four nodes and the proxy, on the `tbsim` network; the nodes differ only in their volumes and their published ports |
| [`Caddyfile`](Caddyfile) | the proxy: S3 over the four, the admin API on node1 |
| [`../Dockerfile`](../Dockerfile) | the container tbsim mounts in: it builds tbsim, and carries it on Alpine with fusermount3 |
| [`garage.toml`](garage.toml) | one config file for all four. A template: the `conf` service fills `@BLOCK_SIZE@` and `@CAPACITY@` in from `config.env` at boot, and the nodes read `.tmp/conf/garage.toml` |
| [`config.env`](config.env) | every value the stack is built from, and the only place each is written: the RPC secret, the admin token, the metrics token, the S3 key, the block size and the capacity. compose.yaml names them with no fallback, and every script here sources it |
| [`node-keys/`](node-keys/) | the four node identities, in hex |
| [`up.sh`](up.sh) | the mounts, the containers, the layout, the key, the bucket. Idempotent. `--capacity <size>` moves what each node claims for one run, over `config.env`'s. Sizes are `KiB`, `MiB`, `GiB`, `TiB` only |
| [`down.sh`](down.sh) | the containers and the mounts; `--purge` also removes `.tmp` |
| [`status.sh`](status.sh) | the containers, the cluster, what it holds -- including how many copies of each block there are and which nodes hold them -- and what that costs: Garage's metadata apart from tbsim's, a node's apart from all four. Reading only |
| [`garage.sh`](garage.sh) | Garage's own CLI in node1: `./garage.sh status`, `./garage.sh stats -a` |
| [`fill.sh`](fill.sh) | tbfill against the stack, with `-block-size` already right from `config.env`; every other flag is tbfill's own |
| `.tmp/` | everything with state: the mounts, the metadata, the SQLite trees, tbsim's log. Git-ignored |

## Static everything

Every value is written once, in `config.env`, and nothing is invented at
start: the token the browser holds, the key a client is configured with and the
IDs in `bootstrap_peers` all survive `./down.sh --purge`. One file is
*rendered* at boot, `garage.toml`, because Garage cannot read two of its
settings from the environment -- see below.

- **The node keys** are in `node-keys/`, and `up.sh` writes each
  into its node's `metadata_dir` as `node_key` and `node_key.pub` before Garage
  starts. So Garage never generates an identity here, and `garage.toml` can
  name all four peers by ID.
- **Every value** is in `config.env`, and written nowhere else. compose.yaml
  names what it needs from there without a fallback, so a missing value stops
  the stack with the name of what is missing instead of becoming a quiet
  default. Every script here passes `--env-file config.env` for the same
  reason, which also means a `docker compose` command run by hand in this
  directory wants that flag:

  ```sh
  docker compose --env-file config.env logs tbsim1
  ```

  The environment still wins over the file, which is how `up.sh --capacity`
  moves the capacity for one run without writing anything.
- **Sizes are binary or refused.** `KiB`, `MiB`, `GiB`, `TiB` -- never `TB`,
  never a bare `T`. Garage reads `T` and `TB` as powers of ten and tbsim reads
  a bare `T` as 1024-based, so one `2T` in `config.env` would be two different
  sizes in one stack: 10 % apart as a capacity, and as a block size every block
  of a fill landing across two of tbfill's pieces and being kept for real.
  `up.sh` checks the capacity and the block size against that before it starts
  anything, and `garage.toml` is rendered from the same value, so there is
  nothing left to spell twice.
- **The secrets** among them reach Garage through the environment and not a
  file: Garage refuses a secret file other users can read.
- **`block_size` and the data dir's `capacity` cannot go that way** -- Garage
  takes only its secrets and its log settings from the environment -- so
  `garage.toml` is a template with `@BLOCK_SIZE@` and `@CAPACITY@` in it, and
  the one-shot `conf` service fills them in from `config.env` before any node
  starts. The nodes bind what it wrote, `.tmp/conf/garage.toml`, never the
  template. So the values are still written once, and a bare
  `docker compose up` renders them as `./up.sh` does.
- **A node reads that file once, when it starts,** so `up.sh` keeps a stamp of
  what the running nodes were given and restarts them when the render changes.
  Without it a block size changed in `config.env` would leave Garage cutting at
  the old size while tbfill seeded pieces of the new, and every block would be
  stored for real.
- **They guard nothing.** Three containers on a workstation, every port on
  loopback, and data that is a seed. Never copy a value from here into a real
  cluster.

## Three copies, whatever the node count

`replication_factor = 3` is three copies of every block in the cluster, not
three copies per node and not one per node. It does not follow the node count:
a fourth node does not make a fourth copy, it only spreads the same three over
more nodes. Measured here, with four nodes in four zones:

| | |
| - | - |
| partitions | 256, as always |
| each node stores | **192** of them -- `storedPartitions` in `GetClusterLayout`, on every one of the four. 256 x 3 / 4 = 192, so each node holds three quarters of the blocks and none of them holds all |
| `partitionSize` | 572,662,306,133 B, so 256 partitions are 133.3 TiB: the 400 TiB the four nodes claim, divided by three |
| copies counted | `./status.sh` sums the RC entries of all four nodes and divides by the distinct blocks. It reads **3.00** |
| zones | `Zone redundancy: maximum`, so each partition's three copies are in three different zones -- which with one zone per node is three different nodes |

What that buys is the same everywhere: a write needs 2 of the 3 to answer and
so does a read (`consistency_mode = "consistent"`, quorum `3 / 2 + 1`), so one
node of the three holding a partition can be gone. That number is the
replication factor's, not the cluster's: four nodes do not make the quorum
larger or the data safer per block. What more nodes buy is capacity, and a
smaller share of the cluster to rebuild when one of them dies.

The general form, for `n` nodes of equal capacity and a replication factor
`rf`: each node stores `256 * rf / n` partitions, the usable capacity is the
raw capacity over `rf`, and the quorum stays `rf / 2 + 1`.

## The disks

Each node's disk is a tbsim mount made by its own container. No sudo, nothing
on the host but a directory:

```
tbsim1 (root, SYS_ADMIN, /dev/fuse)
  mounts at /data  -- rshared -->  .tmp/node1/data on the host
                                        |
                                   bind at start --> node1's /data/d1
```

- **Why a container at all.** A mount made as a user cannot be read by
  docker, which binds as root, unless `/etc/fuse.conf` allows `allow_other`,
  and that is a change to the machine. Root inside the container needs no such
  permission.
- **`-allow-other` is still passed**, because the mount belongs to root and the
  node's container is you (`user: ${TBSIM_UID}:${TBSIM_GID}`). tbsim reports
  its own uid for every file and go-fuse sets no `default_permissions`, so the
  kernel leaves access to the filesystem and the filesystem allows it.
- **`rshared` on the way out.** The mount is made inside the container, so the
  host sees it only if the bind propagates: that is the `propagation: rshared`
  on `tbsim*`'s `/data`. It needs the host's own mount tree to be shared, which
  it is (`findmnt -o PROPAGATION /`).
- **A node's bind is a snapshot, and nothing can change that.** Replace a
  tbsim and the node keeps the dead FUSE connection: every block write fails
  with `Socket not connected (os error 107)`, Garage reports it as a lost
  quorum, and a PUT hangs -- while objects under 3072 bytes carry on working,
  because they are inline and touch no block. Mount propagation does **not**
  fix this: `propagation: rslave` on the node's bind is
  accepted by docker and still leaves the mount private
  (`/proc/<pid>/mountinfo` shows no `master:` tag), because propagation binds a
  mount object, not a path. When the tbsim container goes, its mount dies with
  its namespace and there is no peer group left for a replacement to reach.
  Only a re-bind helps, so the node has to restart. Two things see to it:
  `restart: true` on each node's `depends_on`, which covers a run of `up.sh`
  that replaces a tbsim; and a check in `up.sh` that compares the fuse device
  the node holds with the one on the host and restarts the node when they
  differ, which covers a tbsim restarted by hand. If you restart a tbsim
  yourself, run `./up.sh` afterwards -- it is idempotent, and it will say what
  it repaired.
- **tbsim is in the image.** [`../Dockerfile`](../Dockerfile) builds a
  static tbsim (`CGO_ENABLED=0`, which its pure-Go SQLite allows) and copies
  it onto Alpine plus `fusermount3`, which go-fuse needs because tbsim does not
  set `DirectMount`. `up.sh` builds it on every run, which is a cached no-op
  unless tbsim changed; 21.5 MB, and nothing is published. So a change to tbsim
  is a new image, which makes compose replace the tbsim containers -- and that
  is the case the bullet above is about, which is why `up.sh` builds before it
  starts anything and checks the devices afterwards.
- **One data dir per node, deliberately.** Two tbsim mounts on one host count
  once in `garage status`: Garage sums data dirs by `statvfs` filesystem id and
  the kernel reports 0 for every FUSE mount (tbsim's README, "Open"). The same
  reason `garage status` shows `DataAvail: ?` here.

## What a full fill costs

tbsim makes the blocks free. It does not make Garage's bookkeeping free, and
that is the whole reason to run this:

| | |
| - | - |
| 100 TiB written, at `block_size` 2 MiB | **52.4 M distinct blocks**, 157.3 M copies of them |
| spread over four nodes | about **39.3 M blocks on each**: three quarters, because each partition's three copies are on three of the four |
| as 64 MiB objects | 1.64 M objects, 32 blocks each |
| Garage's metadata | about **2.0 KB per object plus 844 B per block**, measured below -- so about **33 GiB per node**, which holds 39.3 M blocks and three quarters of the objects |
| so `.tmp` | tens of GB of real disk per node at that scale, and it is real on purpose |
| tbsim's own rows | about **4.6 GiB per node**, at ~125 bytes a block |
| time | the fill is CPU-bound on generating bytes, ~1221 MiB/s with 8 workers, so 100 TiB is about **24 hours** of generation before Garage's hashing and replication are added |

So a full 100 TiB is a background job over days, not a coffee break, and the
disk it really needs is the metadata's.

`./status.sh` is what measures that. Its `garage meta` is the number to carry
outside: one node's LMDB, which a cluster on a real disk pays as well, with
`per block` the same figure divided by the blocks. `tbsim rows` is what the
bench itself costs and a real cluster never pays, and every line says whether it
is one node's or all four.

It measures with `du --one-file-system`, which is not a nicety -- without it
`du` walks into the tbsim mounts, believes what they say, and reports the
100 TiB as real disk.

### 1 MiB against 4 MiB, measured here

The same 100 GiB, as 1600 objects of 64 MiB, into a cluster created fresh for
each arm (2026-12-05, `block_size` the only difference):

| | 1 MiB | 4 MiB |
| - | - | - |
| blocks | 102,400 | 25,600 |
| Garage's metadata, one node | 85.5 MiB | 23.7 MiB |
| tbsim's rows, one node | 25.9 MiB | 9.8 MiB |
| overhead, one node | 1 : 1198 | 1 : 4325 |
| the write | 988 s, 103.6 MiB/s | 898 s, 114.0 MiB/s |
| blocks kept for real | 0 | 0 |

- **The metadata falls 3.61 times, not four.** Per block it is dearer at 4 MiB,
  970 B against 876 B, because the per-object cost is spread over a quarter as
  many blocks. The two arms as one linear model separate the terms:

  **metadata per node = about 2.0 KB per object + 844 B per block**
- **So for 100 TiB on one node, in 64 MiB objects:** about **85 GiB** of LMDB
  at 1 MiB and **24 GiB** at 4 MiB. Both fit a 960 GB metadata disk with
  room, so at this object size the data disk fills first either way. It is the
  small-object case that would move, where the object term is paid per block.
- **Writing is 9 % faster at 4 MiB**, and both arms slow by about a third over
  the run as the metadata grows.
- **What this does not say:** seeks, range reads and the time to first byte
  between locations are what the choice of block size mostly rests on, and
  tbsim fakes all three away. It measures the metadata side and nothing else.

### 2 MiB on four nodes, measured here

The arm this stack is set up as now: the same 100 GiB in 64 MiB objects, four
nodes in four zones, `block_size` 2 MiB (2026-12-05). Two things moved at once
against the arms above -- the block size and the node count -- so the columns
are what each setup cost, not one difference isolated:

| | 1 MiB, 3 nodes | 4 MiB, 3 nodes | 2 MiB, 4 nodes |
| - | - | - | - |
| distinct blocks | 102,400 | 25,600 | 51,840 |
| blocks on one node | 102,400, all of them | 25,600, all of them | **38,880**, three quarters |
| Garage's metadata, one node | 85.5 MiB | 23.7 MiB | 34.1 MiB |
| ... all nodes | 256.5 MiB | 71.1 MiB | 136.3 MiB |
| per block, one node | 876 B | 970 B | 919 B |
| the write | 988 s, 103.6 MiB/s | 898 s, 114.0 MiB/s | **535 s, 191.5 MiB/s** |
| blocks kept for real | 0 | 0 | 0 |

- **The cost model carries over the node count.** `2.0 KB per object + 844 B
  per block` from the two arms above predicts 33.6 MiB for a node holding
  38,880 blocks and three quarters of the objects; it measured 34.1 MiB, 1.5 %
  out. So a node's metadata follows what that node holds, and a fourth node cuts
  each node's metadata by a quarter without cutting the cluster's.
- **The write is 68 % faster than the 4 MiB arm**, and that is the fourth
  node, not the block size -- the block size moved the wrong way for speed.
  Every write still goes to three nodes, but the round robin has a fourth
  endpoint to hand it to and each node takes three quarters of the replica
  writes instead of all of them.
- **Every node's resync queue holds one entry per block it has**, 38,922 on
  node1, with the workers idle and no errors: Garage schedules a future
  re-check for each block as it writes it. The data is there -- 77 GB on each
  node's disk, three quarters of three copies.

**The useful thing about 1 MiB: the interesting state arrives sooner.** Tens of
millions of blocks is what the question is about, and at 1 MiB that is 26 M
blocks after **25 TiB**, not 100. A million blocks is
`./fill.sh -objects 15625 -size 64MiB`, and answers most of the question in
an hour.

## What it does not tell you

Everything tbsim's README already says it cannot, which this inherits:

- **Nothing about real disks.** No seeks, no XFS with 26 million inodes, no
  queue depth.
- **Nothing about rebuild time.** A resync between these nodes moves real
  bytes over the loopback and reads them at memory speed. On real hardware the
  network port is the limit, and that number is arithmetic.
- **Nothing about whether a 500 TB host is a good idea.** A green run means
  Garage's bookkeeping held.

What it does tell you is whether the metadata disk or the data disk fills
first, and how `block_size` moves that. At 1 MiB a terabyte of objects carries
four times the block refs that 4 MiB does, so the metadata side gets heavier.
Which way, and by how much, is measured here and not argued.

## When something is wrong

| | |
| - | - |
| nothing wants sudo | by design: tbsim mounts inside its own container, so the machine's `/etc/fuse.conf` is never touched |
| `Socket not connected (os error 107)` in a quorum error, and small objects still work | a node is holding a dead FUSE mount, because its tbsim was replaced under it. `./up.sh` detects it and restarts that node |
| a tbsim is unhealthy | `docker compose --env-file config.env logs tbsim1`; its health check is the mount's own line in `/proc/self/mounts` |
| the image will not pull | set `GARAGE_IMAGE` to one you can pull |
| a node will not join | `./garage.sh status`; the IDs in `garage.toml` must be the `node-keys/*.pub` that `up.sh` wrote into `.tmp/<node>/meta/node_key.pub` |
| a node exits at once | `docker compose --env-file config.env logs conf`, then `.tmp/conf/garage.toml`: a config it cannot parse is the render's fault, not Garage's |
| the layout is half-staged | `./garage.sh layout show`, then `./garage.sh layout revert` or apply the version it names |
| S3 through 20213 fails but a node's own port works | the proxy. `docker compose logs proxy`; a 502 means every node was out, a signature error means something rewrote the Host header |
| `tbsim` network already exists | something else took the name: `docker network rm tbsim` when nothing is on it, or change `networks.tbsim.name` |
| blocks kept for real | tbsim warns on the first one and counts them on exit. At scale it means the saving is gone, so the block size disagreed somewhere. `config.env` is the only place it is written and `garage.toml` is rendered from it, so look at what tbfill was given and at `.tmp/conf/garage.toml` |

## What this is not

Not a production cluster. It is four containers and four FUSE mounts on one
machine.
