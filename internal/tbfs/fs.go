// Package tbfs is tbsim's filesystem: a tree in SQLite whose block bytes are
// made as they are read.
//
// A block written here carries its own seed in its first eight bytes (see
// internal/seeded). tbsim checks every byte against what that seed makes as it
// arrives, and if all of it agrees it keeps the seed and throws the block away.
// What it serves later is byte for byte what was written, so the block hashes
// as Garage says it must.
//
// Anything that does not agree -- Garage's marker, a block some other uploader
// wrote -- keeps its real bytes in the store. Nothing is ever lost and nothing
// is ever served that would fail a scrub.
package tbfs

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/jvassev/tbsim/internal/seeded"
	"github.com/jvassev/tbsim/internal/store"
)

// statBlock is the unit statfs counts in.
const statBlock = 4096

// Config is what a filesystem needs.
type Config struct {
	// Store holds the tree.
	Store *store.Store

	// Capacity is the size statfs reports, in bytes.
	Capacity int64

	// BlockSize is Garage's block_size: how many bytes a full block holds. It
	// sizes the mount's entry count, nothing else -- a block's real length is
	// whatever was written.
	BlockSize int64

	// Hook sees every read and write. Nop when unset.
	Hook Hook

	Log *slog.Logger
}

// An FS is one mount.
type FS struct {
	cfg     Config
	inodes  int64 // how many entries a disk this size holds, for df -i
	keepMax int64 // the most a file whose bytes must be kept may hold
	uid     uint32
	gid     uint32

	// kept counts the files whose bytes had to be stored, which a healthy
	// mount has none of: an uploader that did not follow the convention.
	kept atomic.Int64
}

// New makes a filesystem.
func New(cfg Config) (*FS, error) {
	if cfg.Store == nil {
		return nil, errors.New("tbfs: no store")
	}
	if cfg.BlockSize < 1 {
		return nil, errors.New("tbfs: block size must be at least 1 byte")
	}
	if cfg.Capacity < 1 {
		return nil, errors.New("tbfs: capacity must be at least 1 byte")
	}
	if cfg.Hook == nil {
		cfg.Hook = Nop{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}

	// A disk this size holds this many blocks, plus Garage's two levels of
	// 256 hex directories and room for its markers.
	inodes := cfg.Capacity/cfg.BlockSize + (1 << 17)

	// A file whose bytes must be kept is held in memory until it is flushed.
	// Garage never writes a block file larger than block_size, so twice that
	// is out of its reach: the limit is a backstop against a runaway write,
	// not something a cluster can hit.
	keepMax := cfg.BlockSize * 2
	if keepMax < 1<<20 {
		keepMax = 1 << 20
	}

	return &FS{
		cfg:     cfg,
		inodes:  inodes,
		keepMax: keepMax,
		uid:     uint32(os.Getuid()),
		gid:     uint32(os.Getgid()),
	}, nil
}

// Inodes is how many entries statfs says the mount can hold.
func (f *FS) Inodes() int64 {
	return f.inodes
}

// Kept is how many files the mount had to store the bytes of. Garage's own
// marker does not count; in a healthy run nothing does.
func (f *FS) Kept() int64 {
	return f.kept.Load()
}

// Root is the mount's root directory.
func (f *FS) Root() fs.InodeEmbedder {
	return &node{
		fs: f,
		id: store.RootID,
	}
}

// markerName is the file Garage puts in each data directory to tell whether it
// is still the one it was (garage v2.6.0, src/block/layout.rs,
// MARKER_FILE_NAME). Its bytes are its own, so they are kept, and it is the
// one file that does not mean the convention was broken.
const markerName = "garage-marker"

func (f *FS) attr(row store.Node, a *fuse.Attr) {
	a.Ino = uint64(row.ID)
	a.Size = uint64(row.Size)
	a.Blocks = uint64((row.Size + 511) / 512)
	a.Blksize = statBlock
	a.Mode = row.Mode
	a.Nlink = 1
	if row.IsDir() {
		a.Nlink = 2
	}
	a.Owner = fuse.Owner{
		Uid: f.uid,
		Gid: f.gid,
	}

	secs := uint64(row.Mtime / int64(time.Second))
	nsecs := uint32(row.Mtime % int64(time.Second))
	a.Mtime = secs
	a.Mtimensec = nsecs
	a.Atime = secs
	a.Atimensec = nsecs
	a.Ctime = secs
	a.Ctimensec = nsecs
}

func stable(row store.Node) fs.StableAttr {
	return fs.StableAttr{
		Mode: row.Mode & 0o170000,
		Ino:  uint64(row.ID),
	}
}

// A node is one row of the store, as the kernel sees it.
type node struct {
	fs.Inode

	fs *FS
	id int64
}

var (
	_ = (fs.NodeLookuper)((*node)(nil))
	_ = (fs.NodeReaddirer)((*node)(nil))
	_ = (fs.NodeGetattrer)((*node)(nil))
	_ = (fs.NodeSetattrer)((*node)(nil))
	_ = (fs.NodeCreater)((*node)(nil))
	_ = (fs.NodeOpener)((*node)(nil))
	_ = (fs.NodeMkdirer)((*node)(nil))
	_ = (fs.NodeRmdirer)((*node)(nil))
	_ = (fs.NodeUnlinker)((*node)(nil))
	_ = (fs.NodeRenamer)((*node)(nil))
	_ = (fs.NodeStatfser)((*node)(nil))
	_ = (fs.NodeFsyncer)((*node)(nil))
)

func (n *node) store() *store.Store {
	return n.fs.cfg.Store
}

func (n *node) fail(err error, what string, args ...any) syscall.Errno {
	if errors.Is(err, store.ErrNotFound) {
		return syscall.ENOENT
	}
	if errors.Is(err, store.ErrExists) {
		return syscall.EEXIST
	}
	if errors.Is(err, store.ErrNotEmpty) {
		return syscall.ENOTEMPTY
	}
	if errors.Is(err, store.ErrIsDir) {
		return syscall.EISDIR
	}
	if errors.Is(err, store.ErrNotDir) {
		return syscall.ENOTDIR
	}
	n.fs.cfg.Log.Error(what, append(args, "err", err)...)
	return syscall.EIO
}

func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	row, err := n.store().Lookup(n.id, name)
	if err != nil {
		return nil, n.fail(err, "lookup", "name", name)
	}

	n.fs.attr(row, &out.Attr)
	child := &node{
		fs: n.fs,
		id: row.ID,
	}
	return n.NewInode(ctx, child, stable(row)), 0
}

func (n *node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	rows, err := n.store().Children(n.id)
	if err != nil {
		return nil, n.fail(err, "readdir", "id", n.id)
	}

	entries := make([]fuse.DirEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, fuse.DirEntry{
			Mode: row.Mode,
			Name: row.Name,
			Ino:  uint64(row.ID),
		})
	}
	return fs.NewListDirStream(entries), 0
}

func (n *node) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	row, err := n.store().Get(n.id)
	if err != nil {
		return n.fail(err, "getattr", "id", n.id)
	}
	n.fs.attr(row, &out.Attr)
	return 0
}

func (n *node) Setattr(ctx context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if size, ok := in.GetSize(); ok {
		// What an open handle has been given to write is the file, so it is
		// stored before the truncate: the bytes the truncate keeps are those.
		// Flush leaves the handle with nothing, so it cannot put them back
		// over the new size afterwards.
		open, mine := fh.(*handle)
		if mine {
			if errno := open.Flush(ctx); errno != 0 {
				return errno
			}
		}

		if errno := n.resize(int64(size)); errno != 0 {
			return errno
		}
	}
	if mode, ok := in.GetMode(); ok {
		if err := n.store().SetMode(n.id, mode&0o777); err != nil {
			return n.fail(err, "chmod", "id", n.id)
		}
	}
	if mtime, ok := in.GetMTime(); ok {
		if err := n.store().SetMtime(n.id, mtime.UnixNano()); err != nil {
			return n.fail(err, "set mtime", "id", n.id)
		}
	}
	return n.Getattr(ctx, fh, out)
}

// resize truncates or extends a file. A generated file can shrink and stay
// generated, because the generator makes a prefix of the same stream; growing
// one has to leave zeros behind, which no seed makes, so its bytes become
// real.
func (n *node) resize(size int64) syscall.Errno {
	if size < 0 {
		return syscall.EINVAL
	}

	row, err := n.store().Get(n.id)
	if err != nil {
		return n.fail(err, "resize", "id", n.id)
	}

	if row.Gen && size <= row.Size {
		if err := n.store().SetSeeded(n.id, row.Seed, size); err != nil {
			return n.fail(err, "resize", "id", n.id)
		}
		return 0
	}

	if size > n.fs.keepMax {
		n.fs.cfg.Log.Error(
			"refusing to hold the bytes of a file larger than any block Garage writes",
			"id", n.id,
			"size", size,
			"limit", n.fs.keepMax,
		)
		return syscall.EFBIG
	}

	if row.Gen {
		data := make([]byte, size)
		seeded.Fill(data[:row.Size], row.Seed, 0)
		if err := n.store().SetData(n.id, data); err != nil {
			return n.fail(err, "resize", "id", n.id)
		}
		return 0
	}

	if err := n.store().SetSize(n.id, size); err != nil {
		return n.fail(err, "resize", "id", n.id)
	}
	return 0
}

func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	row, err := n.store().Create(n.id, name, 0o040000|(mode&0o777))
	if err != nil {
		return nil, n.fail(err, "mkdir", "name", name)
	}

	n.fs.attr(row, &out.Attr)
	child := &node{
		fs: n.fs,
		id: row.ID,
	}
	return n.NewInode(ctx, child, stable(row)), 0
}

func (n *node) Rmdir(ctx context.Context, name string) syscall.Errno {
	return n.remove(name)
}

func (n *node) Unlink(ctx context.Context, name string) syscall.Errno {
	return n.remove(name)
}

func (n *node) remove(name string) syscall.Errno {
	row, err := n.store().Lookup(n.id, name)
	if err != nil {
		return n.fail(err, "remove", "name", name)
	}
	if err := n.store().Remove(row.ID); err != nil {
		return n.fail(err, "remove", "name", name)
	}
	return 0
}

func (n *node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	row, err := n.store().Create(n.id, name, 0o100000|(mode&0o777))
	if errors.Is(err, store.ErrExists) {
		// O_CREAT without O_EXCL: open what is already there.
		row, err = n.store().Lookup(n.id, name)
	}
	if err != nil {
		return nil, nil, 0, n.fail(err, "create", "name", name)
	}

	n.fs.attr(row, &out.Attr)
	child := &node{
		fs: n.fs,
		id: row.ID,
	}
	return n.NewInode(ctx, child, stable(row)), n.handle(row), 0, 0
}

func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	row, err := n.store().Get(n.id)
	if err != nil {
		return nil, 0, n.fail(err, "open", "id", n.id)
	}
	return n.handle(row), 0, 0
}

func (n *node) handle(row store.Node) fs.FileHandle {
	return &handle{
		fs:   n.fs,
		node: n,
		id:   row.ID,
		name: row.Name,
	}
}

func (n *node) Fsync(ctx context.Context, fh fs.FileHandle, flags uint32) syscall.Errno {
	return 0
}

// Rename moves an entry. A generated block may only take a name whose bytes
// Garage does not check against a hash.
func (n *node) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	const renameExchange = 0x2
	if flags&renameExchange != 0 {
		return syscall.ENOSYS
	}

	row, err := n.store().Lookup(n.id, name)
	if err != nil {
		return n.fail(err, "rename", "name", name)
	}

	target, ok := newParent.(*node)
	if !ok {
		return syscall.EXDEV
	}

	if err := n.store().Rename(row.ID, target.id, newName); err != nil {
		return n.fail(err, "rename", "name", name)
	}

	return 0
}

func (n *node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	usage, err := n.store().Usage()
	if err != nil {
		return n.fail(err, "statfs")
	}

	free := n.fs.cfg.Capacity - usage.Bytes
	if free < 0 {
		free = 0
	}

	inodes := n.fs.inodes
	if inodes < usage.Files {
		inodes = usage.Files
	}

	out.Bsize = statBlock
	out.Frsize = statBlock
	out.Blocks = uint64(n.fs.cfg.Capacity / statBlock)
	out.Bfree = uint64(free / statBlock)
	out.Bavail = out.Bfree
	out.Files = uint64(inodes)
	out.Ffree = uint64(inodes - usage.Files)
	out.NameLen = 255
	return 0
}

// A handle is one open file.
//
// A handle opened on an empty file -- which is every block Garage writes, since
// it writes to a fresh temporary name -- keeps checking what arrives against
// what its seed makes. As long as every byte agrees, nothing is kept but the
// seed. At the first byte that does not, the handle gives up on the seed,
// rebuilds the part that did agree, and keeps the bytes for real from there.
//
// A handle opened on a file that already holds something reads those bytes
// first, so a write of part of a file changes that part and leaves the rest,
// as a write must.
type handle struct {
	fs   *FS
	node *node
	id   int64
	name string // the name at open, if the node cannot say what it is now

	mu sync.Mutex

	// what the row says, read once, when it is first needed
	loaded bool
	gen    bool
	seed   uint64
	size   int64
	blob   []byte // a kept file's bytes, read once

	// what is being written
	started bool
	match   bool   // every byte so far is what seed makes
	seen    int64  // how far the agreeing bytes reach, which arrive in order
	buf     []byte // the file's bytes, once the seed was given up on
	dirty   bool
}

var (
	_ fs.FileReader  = (*handle)(nil)
	_ fs.FileWriter  = (*handle)(nil)
	_ fs.FileFlusher = (*handle)(nil)
	_ fs.FileFsyncer = (*handle)(nil)
)

// op describes a read or write for a Hook. The name is the entry's name now,
// not at open, so a hook can act on one block by its hash.
func (h *handle) op(off int64, size int) Op {
	name := h.name
	if h.node != nil {
		if path := h.node.Path(nil); path != "" {
			name = filepath.Base(path)
		}
	}

	return Op{
		Name: name,
		ID:   h.id,
		Off:  off,
		Size: size,
	}
}

// load reads the row. The caller holds the lock.
func (h *handle) load() syscall.Errno {
	if h.loaded {
		return 0
	}

	row, err := h.fs.cfg.Store.Get(h.id)
	if err != nil {
		h.fs.cfg.Log.Error("load", "id", h.id, "err", err)
		return syscall.EIO
	}

	h.gen = row.Gen
	h.seed = row.Seed
	h.size = row.Size
	h.blob = nil
	h.loaded = true
	return 0
}

// forget drops what the handle was given to write, and what it knows of the
// row. Whatever changed the file behind it stands.
func (h *handle) forget() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reset()
}

// reset is forget without the lock.
func (h *handle) reset() {
	h.loaded = false
	h.blob = nil
	h.started = false
	h.match = false
	h.seen = 0
	h.buf = nil
	h.dirty = false
}

func (h *handle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if errno := h.fs.cfg.Hook.Read(ctx, h.op(off, len(dest))); errno != 0 {
		return nil, errno
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if errno := h.load(); errno != 0 {
		return nil, errno
	}

	// What is being written is the file, until it is flushed.
	if h.dirty {
		return readFrom(h.buf, dest, off), 0
	}

	if h.gen {
		if off >= h.size {
			return fuse.ReadResultData(nil), 0
		}
		want := h.size - off
		if rest := int64(len(dest)); rest < want {
			want = rest
		}
		seeded.Fill(dest[:want], h.seed, off)
		return fuse.ReadResultData(dest[:want]), 0
	}

	if h.blob == nil {
		blob, err := h.fs.cfg.Store.Data(h.id)
		if err != nil {
			h.fs.cfg.Log.Error("read", "id", h.id, "err", err)
			return nil, syscall.EIO
		}
		h.blob = blob
	}
	return readFrom(h.blob, dest, off), 0
}

// readFrom copies what dest can take of data from off.
func readFrom(data []byte, dest []byte, off int64) fuse.ReadResult {
	if off < 0 || off >= int64(len(data)) {
		return fuse.ReadResultData(nil)
	}
	n := copy(dest, data[off:])
	return fuse.ReadResultData(dest[:n])
}

func (h *handle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if errno := h.fs.cfg.Hook.Write(ctx, h.op(off, len(data))); errno != 0 {
		return 0, errno
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if errno := h.load(); errno != 0 {
		return 0, errno
	}

	if !h.started {
		h.started = true

		if h.size == 0 && off == 0 && len(data) >= seeded.SeedLen {
			// A block carries the seed that makes it in its first eight bytes.
			h.seed = binary.LittleEndian.Uint64(data[:seeded.SeedLen])
			h.match = true
		} else if h.size > 0 {
			// The file already holds something, which a write of part of it
			// must leave alone.
			if errno := h.materialise(); errno != 0 {
				return 0, errno
			}
		}
	}

	if h.match {
		if off != h.seen {
			// Out of order, so there is no telling what the file holds.
			if errno := h.keepPrefix(h.seen); errno != 0 {
				return 0, errno
			}
		} else if same, upTo := h.agrees(data, off); same {
			h.seen += int64(len(data))
			return uint32(len(data)), 0
		} else {
			// Everything before upTo is what the seed makes, so it can be made
			// again; from there the real bytes go in.
			if errno := h.keepPrefix(upTo); errno != 0 {
				return 0, errno
			}
		}
	}

	end := off + int64(len(data))
	if errno := h.room(end); errno != 0 {
		return 0, errno
	}

	if int64(len(h.buf)) < end {
		grown := make([]byte, end)
		copy(grown, h.buf)
		h.buf = grown
	}
	copy(h.buf[off:], data)
	h.dirty = true
	return uint32(len(data)), 0
}

// room says whether the handle may hold a file of size bytes. It is asked
// before anything that size is allocated, so a writer cannot make tbsim take
// the memory and only then be told no.
func (h *handle) room(size int64) syscall.Errno {
	if size <= h.fs.keepMax {
		return 0
	}

	h.fs.cfg.Log.Error(
		"a file whose bytes must be kept is larger than any block Garage writes",
		"name", h.name,
		"size", size,
		"limit", h.fs.keepMax,
	)
	return syscall.ENOSPC
}

// materialise reads what the file already holds into the buffer, so a write of
// part of it keeps the rest. The caller holds the lock.
func (h *handle) materialise() syscall.Errno {
	if errno := h.room(h.size); errno != 0 {
		return errno
	}

	if h.gen {
		h.buf = make([]byte, h.size)
		seeded.Fill(h.buf, h.seed, 0)
		h.dirty = true
		return 0
	}

	blob, err := h.fs.cfg.Store.Data(h.id)
	if err != nil {
		h.fs.cfg.Log.Error("materialise", "id", h.id, "err", err)
		return syscall.EIO
	}

	h.buf = make([]byte, h.size)
	copy(h.buf, blob)
	h.dirty = true
	return 0
}

// agrees says whether data is what the handle's seed makes at off, and if not,
// how far it did agree.
func (h *handle) agrees(data []byte, off int64) (bool, int64) {
	want := make([]byte, len(data))
	seeded.Fill(want, h.seed, off)

	for i := range data {
		if data[i] != want[i] {
			return false, off + int64(i)
		}
	}
	return true, off + int64(len(data))
}

// keepPrefix gives up on the seed and puts the bytes up to upTo, which the seed
// did make, into the buffer. The caller holds the lock.
func (h *handle) keepPrefix(upTo int64) syscall.Errno {
	if errno := h.room(upTo); errno != 0 {
		return errno
	}

	h.buf = make([]byte, upTo)
	seeded.Fill(h.buf, h.seed, 0)
	h.match = false
	h.dirty = true
	return 0
}

func (h *handle) Flush(ctx context.Context) syscall.Errno {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.match && h.seen > 0 {
		if err := h.fs.cfg.Store.SetSeeded(h.id, h.seed, h.seen); err != nil {
			h.fs.cfg.Log.Error("flush", "id", h.id, "err", err)
			return syscall.EIO
		}
		h.reset()
		return 0
	}

	if !h.dirty {
		return 0
	}

	if err := h.fs.cfg.Store.SetData(h.id, h.buf); err != nil {
		h.fs.cfg.Log.Error("flush", "id", h.id, "err", err)
		return syscall.EIO
	}

	// The mount had to keep these bytes, so it fills up for real. Garage's own
	// marker is the one file that is meant to. Say the rest once: at scale it
	// is the whole point gone.
	if h.name != markerName {
		if h.fs.kept.Add(1) == 1 {
			h.fs.cfg.Log.Warn(
				"a file's bytes had to be stored, because they were not the ones a "+
					"seed makes: fill with tbfill, or with the same convention",
				"name", h.name,
			)
		}
	}

	h.reset()
	return 0
}

func (h *handle) Fsync(ctx context.Context, flags uint32) syscall.Errno {
	return h.Flush(ctx)
}
