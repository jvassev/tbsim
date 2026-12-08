package main

import "testing"

// A part must always be a whole number of blocks: Garage cuts an object at
// every block, and a part that is not would put a block across two of the
// pieces tbfill made.
func TestPartSizeIsWholeBlocks(t *testing.T) {
	cases := []struct {
		wanted    int64
		blockSize int64
		want      int64
	}{
		// The object fits one part, which is the default.
		{64 << 20, 4 << 20, 64 << 20},
		{16 << 20, 4 << 20, 16 << 20},
		// Under S3's smallest part, so it is raised -- to a whole number of
		// blocks, which is what used to go wrong.
		{4 << 20, 4 << 20, 8 << 20},
		{1 << 20, 4 << 20, 8 << 20},
		{5 << 20, 4 << 20, 8 << 20},
		{5 << 20, 1 << 20, 5 << 20},
		// A block size that does not divide 5 MiB.
		{1 << 20, 3 << 20, 6 << 20},
		{1 << 20, 10 << 20, 10 << 20},
		// Not a whole number of blocks as asked for, so rounded up.
		{10 << 20, 4 << 20, 12 << 20},
	}

	for _, c := range cases {
		got, err := partSize(c.wanted, c.blockSize)
		if err != nil {
			t.Fatalf("partSize(%d, %d): %v", c.wanted, c.blockSize, err)
		}
		if got != c.want {
			t.Fatalf("partSize(%d, %d) is %d, want %d", c.wanted, c.blockSize, got, c.want)
		}
		if got%c.blockSize != 0 {
			t.Fatalf("partSize(%d, %d) is %d, not a whole number of blocks", c.wanted, c.blockSize, got)
		}
		if got < s3MinPart {
			t.Fatalf("partSize(%d, %d) is %d, under S3's smallest part", c.wanted, c.blockSize, got)
		}
	}
}

func TestPartSizeRejectsNoBlockSize(t *testing.T) {
	if _, err := partSize(1<<20, 0); err == nil {
		t.Fatal("a block size of 0 was accepted")
	}
}

func TestRoundUp(t *testing.T) {
	cases := [][3]int64{
		{0, 4, 0},
		{1, 4, 4},
		{4, 4, 4},
		{5, 4, 8},
	}
	for _, c := range cases {
		if got := roundUp(c[0], c[1]); got != c[2] {
			t.Fatalf("roundUp(%d, %d) is %d, want %d", c[0], c[1], got, c[2])
		}
	}
}
