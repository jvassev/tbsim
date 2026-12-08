package tbfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"github.com/jvassev/tbsim/internal/seeded"
	"github.com/jvassev/tbsim/internal/store"
)

// A mounted tree, so a test can take it down and bring it up again on the same
// database.
type mounted struct {
	point  string
	fs     *FS
	tree   *store.Store
	server *fuse.Server
	down   bool
}

// mountIn mounts dir/mnt on dir/tbsim.db. A test that only needs a mount for
// its own length calls mount instead.
func mountIn(t *testing.T, dir string, hook Hook) *mounted {
	t.Helper()

	tree, err := store.Open(filepath.Join(dir, "tbsim.db"), store.Options{})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	filesystem, err := New(Config{
		Store:     tree,
		Capacity:  testCapacity,
		BlockSize: testBlockSize,
		Hook:      hook,
	})
	if err != nil {
		tree.Close()
		t.Fatalf("new fs: %v", err)
	}

	point := filepath.Join(dir, "mnt")
	if err := os.MkdirAll(point, 0o755); err != nil {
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

	return &mounted{
		point:  point,
		fs:     filesystem,
		tree:   tree,
		server: server,
	}
}

func (m *mounted) close(t *testing.T) {
	t.Helper()

	if m.down {
		return
	}
	m.down = true

	if err := m.server.Unmount(); err != nil {
		t.Errorf("unmount: %v", err)
	}
	if err := m.tree.Close(); err != nil {
		t.Errorf("close store: %v", err)
	}
}

// A write of part of a file leaves the rest, which is what every filesystem
// does and what a seeded one has to rebuild to do.
func TestWriteIntoAnExistingFile(t *testing.T) {
	point, _ := mount(t)

	content := seeded.Bytes(seeded.BlockSeed(11, 0), testBlockSize)
	path := write(t, point, content)

	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	patch := []byte("PATCH")
	if _, err := file.WriteAt(patch, 1000); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	want := bytes.Clone(content)
	copy(want[1000:], patch)

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, want) {
		t.Fatal("the write took the rest of the file with it")
	}
}

// Writing past the end of a file grows it, and the gap reads as zeros.
func TestWritePastTheEnd(t *testing.T) {
	point, _ := mount(t)

	path := filepath.Join(point, "sparse")
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := file.WriteAt([]byte("tail"), 100); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	want := make([]byte, 104)
	copy(want[100:], "tail")

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, want) {
		t.Fatalf("read back %d bytes: %q", len(back), back[:min(len(back), 16)])
	}
}

// Writes that do not arrive in order cannot be checked against the seed, so
// the bytes are kept -- but they must all be there.
func TestOutOfOrderWrites(t *testing.T) {
	point, filesystem := mount(t)

	content := seeded.Bytes(seeded.BlockSeed(12, 0), 64<<10)
	path := filepath.Join(point, "out-of-order")

	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// The tail first, then the head.
	if _, err := file.WriteAt(content[32<<10:], 32<<10); err != nil {
		t.Fatalf("write tail: %v", err)
	}
	if _, err := file.WriteAt(content[:32<<10], 0); err != nil {
		t.Fatalf("write head: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, content) {
		t.Fatal("the file is not what was written")
	}
	if filesystem.Kept() != 1 {
		t.Fatalf("counted %d files kept for real, want 1", filesystem.Kept())
	}
}

// A seeded file shrinks to a prefix of the same stream, so it stays seeded.
func TestTruncateKeepsThePrefix(t *testing.T) {
	point, filesystem := mount(t)

	content := seeded.Bytes(seeded.BlockSeed(13, 0), testBlockSize)
	path := write(t, point, content)

	if err := os.Truncate(path, 1000); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, content[:1000]) {
		t.Fatal("the prefix is not what the seed makes")
	}
	if filesystem.Kept() != 0 {
		t.Fatalf("%d files were kept for real, want none", filesystem.Kept())
	}
}

// Truncating a seeded file longer gives it zeros, which no seed makes, so from
// then on its bytes are kept.
func TestTruncateGrowsWithZeros(t *testing.T) {
	point, _ := mount(t)

	content := seeded.Bytes(seeded.BlockSeed(14, 0), 8192)
	path := write(t, point, content)

	if err := os.Truncate(path, 10000); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	want := make([]byte, 10000)
	copy(want, content)

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, want) {
		t.Fatal("the grown file is not the old bytes and zeros")
	}
}

// O_TRUNC on an open, then a fresh block: the handle must not carry anything
// of the old file into the new one.
func TestTruncateThenWriteAgain(t *testing.T) {
	point, filesystem := mount(t)

	path := filepath.Join(point, "again")
	first := seeded.Bytes(seeded.BlockSeed(15, 0), 64<<10)
	if err := os.WriteFile(path, first, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	second := seeded.Bytes(seeded.BlockSeed(16, 0), 32<<10)
	if err := os.WriteFile(path, second, 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, second) {
		t.Fatalf("read back %d bytes, wanted the second block's %d", len(back), len(second))
	}
	if filesystem.Kept() != 0 {
		t.Fatalf("%d files were kept for real, want none", filesystem.Kept())
	}
}

// A truncate while the file is open is seen by the handle, not written over by
// what it was told before.
func TestTruncateWhileOpen(t *testing.T) {
	point, _ := mount(t)

	path := filepath.Join(point, "shrinking")
	content := seeded.Bytes(seeded.BlockSeed(17, 0), 64<<10)

	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := file.Write(content); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := file.Truncate(1024); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	back, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, content[:1024]) {
		t.Fatalf("read back %d bytes, want 1024 of the stream", len(back))
	}
}

func TestChmodSticks(t *testing.T) {
	point, _ := mount(t)

	path := filepath.Join(point, markerName)
	if err := os.WriteFile(path, []byte("marker"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode is %o", info.Mode().Perm())
	}
}

// Garage renames a block into place from a temporary name in the same
// directory, and moves nothing else. A rename across directories still has to
// work.
func TestRenameAcrossDirectories(t *testing.T) {
	point, _ := mount(t)

	from := filepath.Join(point, "from")
	onto := filepath.Join(point, "onto")
	for _, dir := range []string{from, onto} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	content := seeded.Bytes(seeded.BlockSeed(18, 0), 4096)
	if err := os.WriteFile(filepath.Join(from, "block"), content, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Rename(filepath.Join(from, "block"), filepath.Join(onto, "block")); err != nil {
		t.Fatalf("rename: %v", err)
	}

	back, err := os.ReadFile(filepath.Join(onto, "block"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(back, content) {
		t.Fatal("the renamed block came back different")
	}
	if _, err := os.Stat(filepath.Join(from, "block")); !os.IsNotExist(err) {
		t.Fatalf("the old name is still there: %v", err)
	}
}

// Renaming onto a directory that holds something is refused, as rename(2)
// says. It used to leave the entries underneath with no way back.
func TestRenameRefusesAFullDirectory(t *testing.T) {
	point, _ := mount(t)

	from := filepath.Join(point, "from")
	onto := filepath.Join(point, "onto")
	if err := os.Mkdir(from, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(onto, "child"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	err := os.Rename(from, onto)
	if err == nil {
		t.Fatal("the rename went through")
	}
	// rename(2) allows either answer, and the kernel gives EEXIST from its own
	// cache before the mount is asked at all.
	if !isErrno(err, syscall.ENOTEMPTY) && !isErrno(err, syscall.EEXIST) {
		t.Fatalf("rename gave %v, want ENOTEMPTY or EEXIST", err)
	}
	if _, err := os.Stat(filepath.Join(onto, "child")); err != nil {
		t.Fatalf("the child was lost: %v", err)
	}
}

func isErrno(err error, want syscall.Errno) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == want
}

var errBlockChanged = errors.New("a block did not hash to its name")

// recorder is a Hook that says yes to everything and remembers what it saw.
type recorder struct {
	mu     sync.Mutex
	reads  []Op
	writes []Op
}

func (r *recorder) Read(_ context.Context, op Op) syscall.Errno {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads = append(r.reads, op)
	return 0
}

func (r *recorder) Write(_ context.Context, op Op) syscall.Errno {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes = append(r.writes, op)
	return 0
}

// The seam latency and failure injection hang on: every read and every write
// goes through it, named and offset.
func TestHookSeesEveryOperation(t *testing.T) {
	seen := &recorder{}
	m := mountIn(t, t.TempDir(), seen)
	defer m.close(t)

	content := seeded.Bytes(seeded.BlockSeed(19, 0), 64<<10)
	path := write(t, m.point, content)

	if _, err := os.ReadFile(path); err != nil {
		t.Fatalf("read: %v", err)
	}

	seen.mu.Lock()
	defer seen.mu.Unlock()

	if len(seen.writes) == 0 {
		t.Fatal("the hook saw no write")
	}
	if len(seen.reads) == 0 {
		t.Fatal("the hook saw no read")
	}

	var wrote int64
	for _, op := range seen.writes {
		wrote += int64(op.Size)
		if op.ID == 0 {
			t.Fatal("a write came with no row")
		}
	}
	if wrote != int64(len(content)) {
		t.Fatalf("the hook saw %d bytes written, want %d", wrote, len(content))
	}

	// The read is of the block, under the name Garage filed it as.
	name := filepath.Base(path)
	for _, op := range seen.reads {
		if op.Name != name {
			t.Fatalf("a read came as %q, want %q", op.Name, name)
		}
	}
}

// failing refuses everything, the way failure injection will.
type failing struct {
	errno syscall.Errno
}

func (f failing) Read(context.Context, Op) syscall.Errno {
	return f.errno
}

func (f failing) Write(context.Context, Op) syscall.Errno {
	return f.errno
}

func TestHookCanFailAnOperation(t *testing.T) {
	m := mountIn(t, t.TempDir(), failing{errno: syscall.EIO})
	defer m.close(t)

	path := filepath.Join(m.point, "refused")
	err := os.WriteFile(path, []byte("eight-and-more"), 0o644)
	if err == nil {
		t.Fatal("the write went through")
	}
	if !isErrno(err, syscall.EIO) {
		t.Fatalf("write gave %v, want EIO", err)
	}
}

// Garage writes blocks from several workers at once.
func TestParallelWritesThroughTheMount(t *testing.T) {
	point, filesystem := mount(t)

	const workers = 8
	const each = 4

	var wait sync.WaitGroup
	fail := make(chan error, workers*each)

	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			for i := 0; i < each; i++ {
				content := seeded.Bytes(seeded.BlockSeed(uint64(worker), int64(i)), 64<<10)
				name := blockName(content)
				dir := filepath.Join(point, name[0:2], name[2:4])
				if err := os.MkdirAll(dir, 0o755); err != nil {
					fail <- err
					return
				}

				tmp := filepath.Join(dir, name+".tmpparallel")
				if err := os.WriteFile(tmp, content, 0o644); err != nil {
					fail <- err
					return
				}
				if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
					fail <- err
					return
				}

				back, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					fail <- err
					return
				}
				if blockName(back) != name {
					fail <- errBlockChanged
					return
				}
			}
		}(worker)
	}
	wait.Wait()
	close(fail)

	for err := range fail {
		t.Fatalf("parallel write: %v", err)
	}

	if filesystem.Kept() != 0 {
		t.Fatalf("%d blocks were kept for real, want none", filesystem.Kept())
	}
}

// What Garage sees across a restart of tbsim: the same blocks, hashing to the
// same names, and the same free space.
func TestBlocksSurviveARemount(t *testing.T) {
	dir := t.TempDir()

	first := mountIn(t, dir, nil)

	names := make([]string, 0, 4)
	for i := int64(0); i < 4; i++ {
		content := seeded.Bytes(seeded.BlockSeed(20, i), 64<<10)
		names = append(names, write(t, first.point, content))
	}
	if err := os.WriteFile(filepath.Join(first.point, markerName), []byte("uuid"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	var before syscall.Statfs_t
	if err := syscall.Statfs(first.point, &before); err != nil {
		t.Fatalf("statfs: %v", err)
	}
	first.close(t)

	second := mountIn(t, dir, nil)
	defer second.close(t)

	for _, path := range names {
		back, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read after remount: %v", err)
		}
		if got := blockName(back); got != filepath.Base(path) {
			t.Fatalf("after a remount it hashes to %s, filed as %s", got, filepath.Base(path))
		}
	}

	marker, err := os.ReadFile(filepath.Join(second.point, markerName))
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if string(marker) != "uuid" {
		t.Fatalf("the marker came back as %q", marker)
	}

	var after syscall.Statfs_t
	if err := syscall.Statfs(second.point, &after); err != nil {
		t.Fatalf("statfs: %v", err)
	}
	if after.Bavail != before.Bavail {
		t.Fatalf("free space went from %d to %d over a remount", before.Bavail, after.Bavail)
	}
	if after.Ffree != before.Ffree {
		t.Fatalf("free entries went from %d to %d over a remount", before.Ffree, after.Ffree)
	}
}
