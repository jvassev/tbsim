# tbsim (TerraByte SIMulator)

A FUSE filesystem that stands in for a Garage data disk of any size. The
directory tree lives in SQLite, and a block's bytes are made from a seed as
they are read, so a disk of a hundred terabytes costs a few gigabytes of rows
and no block bytes at all.

It exists to answer one question: **does Garage behave when a node holds tens
of millions of blocks?** Its metadata is real -- Garage's own LMDB, its tables,
its resync queue, its scrub -- and only the block bytes are invented.

[`compose/`](compose/README.md) is where it is pointed at Garage: a four-node
cluster in docker compose with a tbsim disk under each node, and the scripts
that fill it and measure what the bookkeeping costs.

The bytes are not invented loosely. A block comes back byte for byte as it was
written, so it hashes to the name Garage filed it under, and every check Garage
makes passes for the real reason. An object read back through S3 is identical to
the one that went in, ETag included.

As a result you cannot put arbitrary data in a bucket but have to use `tbfill` which
produces the content FUSE knows how to save efficiently.

## How

A block's name is `blake2b(content)`, which cannot be inverted. So the seed
travels **in** the content, put there by the uploader:

```
block = seed (8 bytes, little endian) || ChaCha8(sha256(seed, grain)) for the rest
```

tbsim takes the first eight bytes of an arriving block, keeps them in the row
beside the name, and throws the rest away. On read it writes `seed || stream`
again, which is what was written, so `blake2sum(content) == hash` holds.

Two things make it fit Garage exactly:

- **The payload does not compress.** It is a stream cipher's output. Garage
  tries zstd and throws away a compressed copy that came out no smaller --
  *"Discard the compressed data when it ends up being bigger than the original
  (this happens for incompressible content such as encrypted stuff)"* -- so the
  block is stored `Plain`, which is the form it checks against the hash.
- **Garage cuts an object at fixed `block_size` offsets.** tbfill makes each
  piece a block of its own, with its own seed, so Garage's block *j* is the
  object's piece *j*, byte for byte.

A block's name is `blake2b` in Garage's own shape: **Blake2b-512 truncated to
32 bytes**, which is not Blake2b-256 (v2.6.0, `src/util/data.rs`,
`blake2sum`). Anything computing a name by hand must do the same.

### Nothing is ever lost

tbsim checks every byte against what the seed makes as it arrives. At the first
byte that disagrees it gives up on the seed, rebuilds the part that *did* agree
(it can: the seed makes it), and keeps the bytes for real from there. So a
block written by anything other than tbfill, a short file, a write that arrives
out of order, and Garage's own `garage-marker` all keep their real bytes and
come back exactly. Such a file is held in memory until it is flushed, capped at
twice `-block-size` -- out of reach of Garage, which never writes a block file
larger than `block_size`, so the cap is a backstop and not a setting. The count
of those is logged on exit, and the first one warns -- at scale, blocks kept
for real are the whole point gone.

A file that already holds something behaves as it would anywhere else. A write
of part of it changes that part and leaves the rest, which means the file is
rebuilt from its seed first and then kept for real. A truncate that shortens a
generated file leaves a prefix of the same stream, so it stays generated and
costs nothing; one that lengthens it leaves zeros, which no seed makes, so its
bytes become real.

| | Where it lives |
| - | -------------- |
| the tree: names, directories, sizes, entry count | SQLite rows |
| a block whose bytes its seed makes | 8 bytes of seed, nothing else |
| everything else: the marker, a foreign block | the row's `data` column, byte for byte |
| Garage's own metadata (LMDB, tables, resync queue) | untouched, on a real disk |

## Running it

```sh
make build

# the mount
bin/tbsim -db /var/lib/tbsim/d1.db -mount /storage/sim-d1 -capacity 100T -block-size 4MiB

# fill a cluster through S3; -block-size must be Garage's block_size
bin/tbfill -endpoint 10.0.0.11:3900 -bucket sample \
  -objects 100000 -size 64MiB -block-size 4MiB -parallel 16

# the same through an ingress, which is the one case TLS is wanted
bin/tbfill -endpoint s3.example.com -insecure=false -bucket sample \
  -objects 100000 -size 64MiB -block-size 4MiB -parallel 16

# or lay blocks straight into a mount, to time tbsim with no cluster
bin/tbfill -to /storage/sim-d1 -objects 5000 -size 16MiB -block-size 4MiB
```

### tbsim

| Flag | Does |
| ---- | ---- |
| `-db` | the SQLite file holding the tree |
| `-mount` | where to mount it |
| `-capacity` | the size `statfs` reports, so `df` and Garage agree on how big the disk is |
| `-block-size` | Garage's `block_size`. It sizes the entry count `df -i` reports and nothing else: a block's length is whatever was written |
| `-speed` | the mount's speed **in MiB/s**, reads and writes together. `0`, the default, is no limit, and then there is no hook at all |
| `-sqlite-sync` | SQLite's `synchronous`; `off` by default, since a simulator's tree is worth less than the speed of filling it |
| `-allow-other` | let other users reach the mount |
| `-rescan` | count the tree's bytes and entries again before mounting. The triggers keep them right, so this is for a tree something else has changed |
| `-debug` | log every FUSE call |

It is simplest to run on the host. FUSE in a container wants `/dev/fuse`,
`CAP_SYS_ADMIN` and mount propagation; [`compose/`](compose/README.md) shows
how. Point Garage's `data_dir` at the mount, with a `capacity` that agrees with
`-capacity`.

Garage needs no particular configuration. `compression_level` may be set or
not: the payload will not compress either way.

### tbfill

`-objects` objects of `-size` bytes, keyed `<prefix><number>`, the object's
number being its seed. `-from` carries on where a run stopped without repeating
a seed. `-verify` reads every object back and compares it with what its seeds
make, which is the whole design in one call: if it passes against a tbsim
mount, the blocks hashed, Garage served them, and nothing was stored.

`-part` must be a whole number of blocks, or a block would land across two
pieces and none of them would be the bytes its seed makes. One part per object
by default.

`-insecure` is on by default: a fill goes straight at a node's `s3_api` port,
which speaks plain HTTP. Pass `-insecure=false` to go through an ingress
instead.

### What df says

The bytes and the entry count are kept by SQLite triggers, in the same
transaction as the change, so `df` and `df -i` are right even after a `kill -9`:

```
$ df -h /storage/sim-d1
Size  Used Avail Use%
100T   79G  100T   1%

$ df -i /storage/sim-d1
  Inodes IUsed    IFree IUse%
26345472 37489 26307983    1%
```

## Measured, on a laptop

5000 objects of 16 MiB, so 20 000 blocks of 4 MiB, laid straight into the
mount with `tbfill -to`, 8 workers:

| | |
| - | - |
| apparent size on the mount | 79 GiB |
| SQLite | 4.8 MB, about **125 bytes a row** |
| so 25 M blocks (a 100 TB node) | about **3 GiB** of rows |
| blocks kept for real | **0** |
| fill | 1221 MiB/s, about **305 blocks a second** |
| read | about **858 MiB/s**, one reader |
| read and hash, to check | 391 MiB/s, python's own hashing included |
| generator alone | about **1490 MiB/s** per core |

400 blocks were read back through the mount and hashed by an independent
implementation (python's `hashlib.blake2b(data).digest()[:32]`): **none wrong.**

The fill is CPU-bound, and it is where hash-correctness is paid for: every
block is generated by the writer, then generated again and compared by tbsim,
so 4 MiB of block costs about 12 MiB of ChaCha8. 8 workers used 3.4 cores. At
305 blocks a second the 25 M blocks of a 100 TB node take about a day; more
workers will cut that, and a real fill through Garage adds its hashing and its
replication on top.

## Throttling

At `-speed 0`, the default, the mount serves blocks at memory speed, about
1 GiB/s, which no disk does, and nothing stands between Garage and the
generator. A rate holds it back:

```sh
bin/tbsim … -speed 125     # 125 MiB/s, what a 1 Gbit/s port carries
bin/tbsim … -speed 0.5     # a disk having a very bad day
```

The unit is MiB/s, and fractions are allowed -- unlike the mount's other size
flags, which are plain sizes.

One bucket covers the whole mount, so reads and writes compete for it, as they
do for a disk and the port in front of it. A burst of one second's traffic goes
free, and a request larger than that still passes in one go, so a very slow
mount does not deadlock on the kernel's 1 MiB writes.

Measured through a mount, reading 160 MiB:

| `-speed` | what came out |
| -------- | ------------- |
| `0` | 981 MiB/s |
| `64` | 66.5 MiB/s |
| `16` | 16.1 MiB/s |

The rate holds to within about a tenth, and what it misses it misses on the
slow side: the first burst is free, and generating the bytes costs a little on
top.

It is built on `golang.org/x/time/rate`.

## Latency and failure injection

`internal/tbfs/hook.go` is the seam. A `Hook` sees every read and write before
it happens and can wait or fail:

```go
type Hook interface {
	Read(context.Context, Op) syscall.Errno
	Write(context.Context, Op) syscall.Errno
}
```

`Nop` is the default and does neither; `Throttle` is one already, so a new hook
has a working example to follow. An `Op` carries the entry's name -- for a
block, its hash -- its row, the offset and the size, so a hook can be made to
hit one block, one directory, or a share of all traffic. The context is the
request's: a hook that waits is interrupted when the kernel gives up, which is
why it is in the signature.

## What tbsim does not tell you

- **Anything about real disks.** No seeks, no XFS with 25 million inodes, no
  queue depth. Those are exactly what `block_size` was chosen for.
- **Rebuild time.** A resync between simulated nodes moves real bytes over the
  real network, but they are served at memory speed. On real hardware the
  network port is the limit, and that number is arithmetic.
- **Whether a 500 TB host is a good idea.** A green tbsim run means Garage's
  bookkeeping held, not that the hardware will.

## Open

- **Several mounts look like one filesystem to Garage.** With more than one
  `data_dir`, Garage sums them by `statvfs` filesystem id
  (`src/rpc/system.rs:906`), and FUSE's statfs reply has no such field: the
  kernel reports id 0 for every mount. Two tbsim mounts on one host therefore
  count once in `garage status` and in the node's data-disk metric. Placement
  is unaffected, since it comes from the layout and the configured capacities.
  Until there is a way around it, give a simulated node one data dir.
- **Garage, yes; a real cluster, not yet.** `tbfill -verify` passes against
  the four-node bench in [`compose/`](compose/README.md) -- 100 GiB in, read
  back, no block kept for real -- but nothing has run against a cluster whose
  nodes are not on one machine.
- **Rate-limiting is very primitive**, Also no failure injection implemented yet

## Checks

`make ci-test` -- `go vet`, `gofmt -l` and every test under the race detector,
in a shuffled order. The tests that need a mount skip themselves where `/dev/fuse` is not there.
