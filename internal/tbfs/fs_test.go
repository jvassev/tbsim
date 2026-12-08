package tbfs

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/crypto/blake2b"

	"github.com/jvassev/tbsim/internal/seeded"
	"github.com/jvassev/tbsim/internal/store"
)

const (
	testBlockSize = 4 << 20
	testCapacity  = 100 << 40
)

// blockName is a block's name, the way Garage makes it: Blake2b-512 cut down
// to 32 bytes, which is not the same as Blake2b-256 (v2.6.0,
// src/util/data.rs, blake2sum).
func blockName(content []byte) string {
	sum := blake2b.Sum512(content)
	return hex.EncodeToString(sum[:32])
}

func mount(t *testing.T) (string, *FS) {
	t.Helper()

	dir := t.TempDir()
	tree, err := store.Open(filepath.Join(dir, "tbsim.db"), store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	filesystem, err := New(Config{
		Store:     tree,
		Capacity:  testCapacity,
		BlockSize: testBlockSize,
	})
	if err != nil {
		t.Fatalf("new fs: %v", err)
	}

	point := filepath.Join(dir, "mnt")
	if err := os.Mkdir(point, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	ttl := time.Hour
	server, err := fs.Mount(point, filesystem.Root(), &fs.Options{
		AttrTimeout:  &ttl,
		EntryTimeout: &ttl,
		MountOptions: fuse.MountOptions{
			Name:          "tbsim",
			DisableXAttrs: true,
			MaxWrite:      1 << 20,
		},
	})
	if err != nil {
		tree.Close()
		t.Skipf("cannot mount, no FUSE here: %v", err)
	}

	t.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			t.Errorf("unmount: %v", err)
		}
		tree.Close()
	})
	return point, filesystem
}

// write does what Garage does with a block: a temporary name, then a rename to
// the hash of the content.
func write(t *testing.T, point string, content []byte) string {
	t.Helper()

	name := blockName(content)
	dir := filepath.Join(point, name[0:2], name[2:4])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	tmp := filepath.Join(dir, name+".tmpdeadbeef")
	if err := os.WriteFile(tmp, content, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		t.Fatalf("rename: %v", err)
	}
	return filepath.Join(dir, name)
}

// The whole point: a block comes back byte for byte, so it hashes to the name
// Garage filed it under. This is Garage's own check.
func TestBlockHashesToItsName(t *testing.T) {
	point, _ := mount(t)

	for _, size := range []int64{seeded.SeedLen, 1024, testBlockSize, testBlockSize + 7} {
		content := seeded.Bytes(seeded.BlockSeed(1, size), size)
		path := write(t, point, content)

		back, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !bytes.Equal(back, content) {
			t.Fatalf("size %d: came back different", size)
		}
		if got := blockName(back); got != filepath.Base(path) {
			t.Fatalf("size %d: hashes to %s, filed as %s", size, got, filepath.Base(path))
		}
	}
}

// Two mounts must serve one block the same, which is what lets a resync
// between simulated nodes agree.
func TestMountsAgree(t *testing.T) {
	first, _ := mount(t)
	second, _ := mount(t)

	content := seeded.Bytes(7, testBlockSize)
	one := write(t, first, content)
	two := write(t, second, content)

	a, err := os.ReadFile(one)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	b, err := os.ReadFile(two)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("two mounts served one block differently")
	}
}

// Garage's marker, and anything else short of a block, keeps its bytes.
func TestMarkerKeepsItsBytes(t *testing.T) {
	point, _ := mount(t)

	path := filepath.Join(point, "garage-marker")
	if err := os.WriteFile(path, []byte("a-marker-uuid"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "a-marker-uuid" {
		t.Fatalf("marker reads back as %q", got)
	}
}

// A block whose bytes are not the ones its seed makes is kept for real, and
// still comes back exactly.
func TestForeignBlockIsKept(t *testing.T) {
	point, filesystem := mount(t)

	content := make([]byte, 64<<10)
	if _, err := rand.Read(content); err != nil {
		t.Fatalf("rand: %v", err)
	}
	path := write(t, point, content)

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, content) {
		t.Fatal("a foreign block came back different")
	}
	if got := blockName(back); got != filepath.Base(path) {
		t.Fatalf("hashes to %s, filed as %s", got, filepath.Base(path))
	}
	if filesystem.Kept() != 1 {
		t.Fatalf("counted %d files kept for real, want 1", filesystem.Kept())
	}
}

// A block that starts as its seed says and then goes its own way must still
// come back byte for byte: the part that agreed is rebuilt from the seed.
func TestBlockThatStopsAgreeing(t *testing.T) {
	point, filesystem := mount(t)

	// A block the size Garage writes, going its own way in a later write.
	content := seeded.Bytes(1234, testBlockSize)
	content[(2<<20)+500] ^= 0xFF
	path := write(t, point, content)

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, content) {
		t.Fatal("the block came back different")
	}
	if got := blockName(back); got != filepath.Base(path) {
		t.Fatalf("hashes to %s, filed as %s", got, filepath.Base(path))
	}
	if filesystem.Kept() != 1 {
		t.Fatalf("counted %d files kept for real, want 1", filesystem.Kept())
	}
}

func TestStatfsReportsCapacity(t *testing.T) {
	point, filesystem := mount(t)

	var before syscall.Statfs_t
	if err := syscall.Statfs(point, &before); err != nil {
		t.Fatalf("statfs: %v", err)
	}
	if total := int64(before.Blocks) * int64(before.Bsize); total != testCapacity {
		t.Fatalf("statfs says %d bytes, want %d", total, testCapacity)
	}
	if int64(before.Files) != filesystem.Inodes() {
		t.Fatalf("statfs says %d entries, want %d", before.Files, filesystem.Inodes())
	}

	content := seeded.Bytes(3, testBlockSize)
	write(t, point, content)

	var after syscall.Statfs_t
	if err := syscall.Statfs(point, &after); err != nil {
		t.Fatalf("statfs: %v", err)
	}

	taken := (int64(before.Bavail) - int64(after.Bavail)) * int64(after.Bsize)
	if taken < int64(len(content)) {
		t.Fatalf("one block took %d bytes of free space, want at least %d", taken, len(content))
	}

	// The block and its two hex directories.
	if before.Ffree-after.Ffree != 3 {
		t.Fatalf("one block took %d entries, want 3", before.Ffree-after.Ffree)
	}
}

func TestUnlinkGivesItBack(t *testing.T) {
	point, _ := mount(t)
	path := write(t, point, seeded.Bytes(4, testBlockSize))

	var full syscall.Statfs_t
	if err := syscall.Statfs(point, &full); err != nil {
		t.Fatalf("statfs: %v", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}

	var empty syscall.Statfs_t
	if err := syscall.Statfs(point, &empty); err != nil {
		t.Fatalf("statfs: %v", err)
	}
	if empty.Bavail <= full.Bavail {
		t.Fatalf("free space did not come back: %d then %d", full.Bavail, empty.Bavail)
	}
	if empty.Ffree != full.Ffree+1 {
		t.Fatalf("free entries went from %d to %d", full.Ffree, empty.Ffree)
	}
}

// Garage writes a block it already holds again, to the same name.
func TestWritingTheSameBlockTwice(t *testing.T) {
	point, _ := mount(t)
	content := seeded.Bytes(5, testBlockSize)
	write(t, point, content)

	var before syscall.Statfs_t
	if err := syscall.Statfs(point, &before); err != nil {
		t.Fatalf("statfs: %v", err)
	}

	path := write(t, point, content)

	var after syscall.Statfs_t
	if err := syscall.Statfs(point, &after); err != nil {
		t.Fatalf("statfs: %v", err)
	}
	if after.Ffree != before.Ffree {
		t.Fatalf("free entries went from %d to %d", before.Ffree, after.Ffree)
	}
	if after.Bavail != before.Bavail {
		t.Fatalf("free space went from %d to %d", before.Bavail, after.Bavail)
	}

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, content) {
		t.Fatal("the block came back different")
	}
}

// The tree and its counters survive a restart, which is what Garage needs.
func TestTreeSurvivesRemount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tbsim.db")

	tree, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	row, err := tree.Create(store.RootID, "garage-marker", 0o100644)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetData(row.ID, []byte("marker")); err != nil {
		t.Fatalf("set data: %v", err)
	}
	seedRow, err := tree.Create(store.RootID, "block", 0o100644)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetSeeded(seedRow.ID, 0xFFFFFFFFFFFFFFFF, 4096); err != nil {
		t.Fatalf("set seeded: %v", err)
	}
	if err := tree.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	again, err := store.Open(path, store.Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer again.Close()

	found, err := again.Lookup(store.RootID, "block")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if found.Seed != 0xFFFFFFFFFFFFFFFF {
		t.Fatalf("seed came back as %#x", found.Seed)
	}
	if !found.Gen {
		t.Fatal("the row lost that it is generated")
	}

	usage, err := again.Usage()
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if usage.Bytes != int64(len("marker"))+4096 {
		t.Fatalf("used %d bytes after a remount", usage.Bytes)
	}
	// The root, the marker and the block.
	if usage.Files != 3 {
		t.Fatalf("counted %d entries after a remount", usage.Files)
	}
}

// The whole chain, short of Garage itself: an object from tbfill's generator,
// cut where Garage cuts, every piece written as a block and read back, and
// every block hashing to the name it was filed under.
func TestObjectThroughTheMount(t *testing.T) {
	point, filesystem := mount(t)

	const blockSize = testBlockSize
	object, err := seeded.NewObject(7, 5*blockSize+321, blockSize)
	if err != nil {
		t.Fatalf("new object: %v", err)
	}

	for j := int64(0); j < object.Pieces(); j++ {
		piece := object.Piece(j)
		path := write(t, point, piece)

		back, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("piece %d: read: %v", j, err)
		}
		if !bytes.Equal(back, piece) {
			t.Fatalf("piece %d came back different", j)
		}
		if got := blockName(back); got != filepath.Base(path) {
			t.Fatalf("piece %d hashes to %s, filed as %s", j, got, filepath.Base(path))
		}
	}

	if filesystem.Kept() != 0 {
		t.Fatalf("%d of the object's blocks were kept for real, want none", filesystem.Kept())
	}
}
