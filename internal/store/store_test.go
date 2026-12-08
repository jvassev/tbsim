package store

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()

	tree, err := Open(filepath.Join(t.TempDir(), "tbsim.db"), Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := tree.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return tree
}

func usage(t *testing.T, tree *Store) Usage {
	t.Helper()

	got, err := tree.Usage()
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	return got
}

const (
	dirMode  = 0o040755
	fileMode = 0o100644
)

func TestRootIsThere(t *testing.T) {
	tree := open(t)

	root, err := tree.Get(RootID)
	if err != nil {
		t.Fatalf("get root: %v", err)
	}
	if !root.IsDir() {
		t.Fatal("the root is not a directory")
	}
	if got := usage(t, tree); got.Files != 1 || got.Bytes != 0 {
		t.Fatalf("a new tree holds %+v", got)
	}
}

func TestCountersFollowEveryChange(t *testing.T) {
	tree := open(t)

	file, err := tree.Create(RootID, "a", fileMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := usage(t, tree); got.Files != 2 || got.Bytes != 0 {
		t.Fatalf("after a create: %+v", got)
	}

	if err := tree.SetData(file.ID, []byte("hello")); err != nil {
		t.Fatalf("set data: %v", err)
	}
	if got := usage(t, tree); got.Bytes != 5 {
		t.Fatalf("after 5 bytes: %+v", got)
	}

	if err := tree.SetSeeded(file.ID, 42, 4096); err != nil {
		t.Fatalf("set seeded: %v", err)
	}
	if got := usage(t, tree); got.Bytes != 4096 {
		t.Fatalf("after seeding: %+v", got)
	}

	if err := tree.Remove(file.ID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if got := usage(t, tree); got.Files != 1 || got.Bytes != 0 {
		t.Fatalf("after a remove: %+v", got)
	}
}

func TestRescanAgreesWithTheCounters(t *testing.T) {
	tree := open(t)

	for _, name := range []string{"a", "b", "c"} {
		row, err := tree.Create(RootID, name, fileMode)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if err := tree.SetSeeded(row.ID, 1, 1000); err != nil {
			t.Fatalf("set seeded: %v", err)
		}
	}

	before := usage(t, tree)
	if err := tree.Rescan(); err != nil {
		t.Fatalf("rescan: %v", err)
	}
	if after := usage(t, tree); after != before {
		t.Fatalf("rescan changed %+v into %+v", before, after)
	}
}

func TestCreateRefusesATakenName(t *testing.T) {
	tree := open(t)

	if _, err := tree.Create(RootID, "a", fileMode); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := tree.Create(RootID, "a", fileMode); !errors.Is(err, ErrExists) {
		t.Fatalf("the second create gave %v, want ErrExists", err)
	}
}

func TestRemoveRefusesAFullDirectory(t *testing.T) {
	tree := open(t)

	dir, err := tree.Create(RootID, "d", dirMode)
	if err != nil {
		t.Fatalf("create dir: %v", err)
	}
	if _, err := tree.Create(dir.ID, "a", fileMode); err != nil {
		t.Fatalf("create file: %v", err)
	}

	if err := tree.Remove(dir.ID); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("remove gave %v, want ErrNotEmpty", err)
	}
}

// A rename replaces a file, and the replaced bytes leave the total with it.
func TestRenameReplacesAFile(t *testing.T) {
	tree := open(t)

	from, err := tree.Create(RootID, "from", fileMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetSeeded(from.ID, 1, 100); err != nil {
		t.Fatalf("set seeded: %v", err)
	}

	onto, err := tree.Create(RootID, "onto", fileMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetData(onto.ID, []byte("replaced")); err != nil {
		t.Fatalf("set data: %v", err)
	}

	if err := tree.Rename(from.ID, RootID, "onto"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	got := usage(t, tree)
	if got.Files != 2 {
		t.Fatalf("after replacing one of two files: %d entries", got.Files)
	}
	if got.Bytes != 100 {
		t.Fatalf("the replaced bytes stayed in the total: %+v", got)
	}
	if _, err := tree.Lookup(RootID, "from"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the old name is still there: %v", err)
	}
}

// Renaming onto a directory that still holds something must be refused, as it
// is on a real filesystem. It used to orphan the rows underneath and leave
// their bytes in the total for good.
func TestRenameRefusesAFullDirectory(t *testing.T) {
	tree := open(t)

	from, err := tree.Create(RootID, "from", dirMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	onto, err := tree.Create(RootID, "onto", dirMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	child, err := tree.Create(onto.ID, "child", fileMode)
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	if err := tree.SetData(child.ID, []byte("eight 88")); err != nil {
		t.Fatalf("set data: %v", err)
	}

	before := usage(t, tree)
	if err := tree.Rename(from.ID, RootID, "onto"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("rename gave %v, want ErrNotEmpty", err)
	}
	if after := usage(t, tree); after != before {
		t.Fatalf("the refused rename changed %+v into %+v", before, after)
	}
	if _, err := tree.Lookup(onto.ID, "child"); err != nil {
		t.Fatalf("the child was lost: %v", err)
	}
}

func TestRenameRefusesMixingFilesAndDirectories(t *testing.T) {
	tree := open(t)

	file, err := tree.Create(RootID, "file", fileMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	dir, err := tree.Create(RootID, "dir", dirMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := tree.Rename(file.ID, RootID, "dir"); !errors.Is(err, ErrIsDir) {
		t.Fatalf("a file onto a directory gave %v, want ErrIsDir", err)
	}
	if err := tree.Rename(dir.ID, RootID, "file"); !errors.Is(err, ErrNotDir) {
		t.Fatalf("a directory onto a file gave %v, want ErrNotDir", err)
	}
}

// An empty directory may be replaced, as rename(2) allows.
func TestRenameReplacesAnEmptyDirectory(t *testing.T) {
	tree := open(t)

	from, err := tree.Create(RootID, "from", dirMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := tree.Create(RootID, "onto", dirMode); err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := tree.Rename(from.ID, RootID, "onto"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if got := usage(t, tree); got.Files != 2 {
		t.Fatalf("after replacing an empty directory: %d entries", got.Files)
	}
}

func TestRenameOntoItself(t *testing.T) {
	tree := open(t)

	row, err := tree.Create(RootID, "a", fileMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetData(row.ID, []byte("kept")); err != nil {
		t.Fatalf("set data: %v", err)
	}

	if err := tree.Rename(row.ID, RootID, "a"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if got := usage(t, tree); got.Files != 2 || got.Bytes != 4 {
		t.Fatalf("renaming a file onto itself left %+v", got)
	}
	data, err := tree.Data(row.ID)
	if err != nil {
		t.Fatalf("data: %v", err)
	}
	if string(data) != "kept" {
		t.Fatalf("the bytes became %q", data)
	}
}

func TestSetSizeZeroFillsAndTruncates(t *testing.T) {
	tree := open(t)

	row, err := tree.Create(RootID, "a", fileMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetData(row.ID, []byte("abcdef")); err != nil {
		t.Fatalf("set data: %v", err)
	}

	if err := tree.SetSize(row.ID, 9); err != nil {
		t.Fatalf("grow: %v", err)
	}
	data, err := tree.Data(row.ID)
	if err != nil {
		t.Fatalf("data: %v", err)
	}
	if string(data) != "abcdef\x00\x00\x00" {
		t.Fatalf("grown to %q", data)
	}

	if err := tree.SetSize(row.ID, 3); err != nil {
		t.Fatalf("shrink: %v", err)
	}
	data, err = tree.Data(row.ID)
	if err != nil {
		t.Fatalf("data: %v", err)
	}
	if string(data) != "abc" {
		t.Fatalf("shrunk to %q", data)
	}
	if got := usage(t, tree); got.Bytes != 3 {
		t.Fatalf("after a shrink: %+v", got)
	}
}

// A generated row's size is not set this way: no seed makes the zeros a file
// grows into, so the caller has to decide.
func TestSetSizeRefusesAGeneratedRow(t *testing.T) {
	tree := open(t)

	row, err := tree.Create(RootID, "a", fileMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetSeeded(row.ID, 7, 100); err != nil {
		t.Fatalf("set seeded: %v", err)
	}
	if err := tree.SetSize(row.ID, 200); err == nil {
		t.Fatal("a generated row was resized")
	}
}

func TestSetModeKeepsTheType(t *testing.T) {
	tree := open(t)

	row, err := tree.Create(RootID, "d", dirMode)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := tree.SetMode(row.ID, 0o700); err != nil {
		t.Fatalf("set mode: %v", err)
	}

	again, err := tree.Get(row.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !again.IsDir() {
		t.Fatal("it stopped being a directory")
	}
	if again.Mode&0o777 != 0o700 {
		t.Fatalf("mode is %o", again.Mode&0o777)
	}
}

// uint64 seeds have to survive SQLite's signed INTEGER.
func TestSeedsRoundTrip(t *testing.T) {
	tree := open(t)

	seeds := []uint64{
		0,
		1,
		1 << 63,
		0xFFFFFFFFFFFFFFFF,
	}
	for i, seed := range seeds {
		row, err := tree.Create(RootID, string(rune('a'+i)), fileMode)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if err := tree.SetSeeded(row.ID, seed, 10); err != nil {
			t.Fatalf("set seeded: %v", err)
		}

		again, err := tree.Get(row.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if again.Seed != seed {
			t.Fatalf("seed %#x came back as %#x", seed, again.Seed)
		}
	}
}

// Two processes on one tree would interleave their writes, so the second is
// refused.
func TestOneProcessAtATime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tbsim.db")

	first, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	second, err := Open(path, Options{})
	if err == nil {
		second.Close()
		first.Close()
		t.Fatal("two stores opened one tree")
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("the second open gave %v, want ErrLocked", err)
	}

	// Once the first lets go, the tree can be opened again.
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	again, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("reopen after close: %v", err)
	}
	again.Close()
}

// The writes of a fill arrive from several workers at once.
func TestConcurrentCreates(t *testing.T) {
	tree := open(t)

	const workers = 8
	const each = 25

	var wait sync.WaitGroup
	fail := make(chan error, workers)

	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			for i := 0; i < each; i++ {
				name := string(rune('a'+worker)) + string(rune('a'+i))
				row, err := tree.Create(RootID, name, fileMode)
				if err != nil {
					fail <- err
					return
				}
				if err := tree.SetSeeded(row.ID, uint64(worker*each+i), 100); err != nil {
					fail <- err
					return
				}
			}
		}(worker)
	}
	wait.Wait()
	close(fail)

	for err := range fail {
		t.Fatalf("concurrent write: %v", err)
	}

	got := usage(t, tree)
	if got.Files != workers*each+1 {
		t.Fatalf("counted %d entries, want %d", got.Files, workers*each+1)
	}
	if got.Bytes != workers*each*100 {
		t.Fatalf("counted %d bytes, want %d", got.Bytes, workers*each*100)
	}
}
