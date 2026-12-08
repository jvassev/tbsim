package seeded

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"io"
	"testing"
)

func TestBlockCarriesItsSeed(t *testing.T) {
	block := Bytes(0xDEADBEEFCAFEBABE, 1024)
	if got := binary.LittleEndian.Uint64(block[:SeedLen]); got != 0xDEADBEEFCAFEBABE {
		t.Fatalf("the block starts with %#x", got)
	}
}

// What tbsim relies on: the bytes do not depend on how they are asked for.
func TestFillAgreesAtEveryOffset(t *testing.T) {
	const size = 3*grain + 777
	whole := Bytes(7, size)

	for _, chunk := range []int64{1, 5, SeedLen, 4096, size} {
		got := make([]byte, 0, size)
		buf := make([]byte, chunk)
		for off := int64(0); off < size; off += chunk {
			want := chunk
			if rest := size - off; rest < want {
				want = rest
			}
			Fill(buf[:want], 7, off)
			got = append(got, buf[:want]...)
		}
		if !bytes.Equal(got, whole) {
			t.Fatalf("chunk %d: differs from one fill", chunk)
		}
	}
}

func TestSeedDecidesBytes(t *testing.T) {
	if bytes.Equal(Bytes(1, 8192), Bytes(2, 8192)) {
		t.Fatal("two seeds gave the same bytes")
	}
	if !bytes.Equal(Bytes(1, 8192), Bytes(1, 8192)) {
		t.Fatal("one seed gave two answers")
	}
}

// The property the hashes rest on: reading an object and cutting it where
// Garage cuts gives exactly the blocks tbsim will serve.
func TestObjectCutsIntoItsBlocks(t *testing.T) {
	const chunk = 64 << 10
	sizes := []int64{
		1,
		chunk - 1,
		chunk,
		chunk + 1,
		3*chunk + 123,
	}

	for _, size := range sizes {
		object, err := NewObject(42, size, chunk)
		if err != nil {
			t.Fatalf("new object: %v", err)
		}

		body, err := io.ReadAll(object)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if int64(len(body)) != size {
			t.Fatalf("size %d: read %d bytes", size, len(body))
		}

		for j := int64(0); j < object.Pieces(); j++ {
			from := j * chunk
			to := from + object.PieceLen(j)
			if !bytes.Equal(body[from:to], object.Piece(j)) {
				t.Fatalf("size %d: piece %d is not the block", size, j)
			}
		}
	}
}

// Two objects must not share a block, or Garage would hold one where the
// simulation wanted two.
func TestObjectsDoNotShareBlocks(t *testing.T) {
	seen := make(map[uint64]struct{})
	for object := uint64(0); object < 200; object++ {
		for piece := int64(0); piece < 50; piece++ {
			seed := BlockSeed(object, piece)
			if _, ok := seen[seed]; ok {
				t.Fatalf("object %d piece %d repeats a seed", object, piece)
			}
			seen[seed] = struct{}{}
		}
	}
}

// An S3 client retries a failed upload by seeking back, so the same object
// must come out twice.
func TestSeekStartsOver(t *testing.T) {
	object, err := NewObject(5, 10<<10, 4<<10)
	if err != nil {
		t.Fatalf("new object: %v", err)
	}

	first, err := io.ReadAll(object)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if at, err := object.Seek(0, io.SeekStart); err != nil || at != 0 {
		t.Fatalf("seek: %d, %v", at, err)
	}

	again, err := io.ReadAll(object)
	if err != nil {
		t.Fatalf("read again: %v", err)
	}
	if !bytes.Equal(first, again) {
		t.Fatal("a sought-back object read differently")
	}
}

func TestSeekAndReadAtAgree(t *testing.T) {
	const chunk = 4 << 10
	object, err := NewObject(5, 10<<10, chunk)
	if err != nil {
		t.Fatalf("new object: %v", err)
	}

	whole, err := io.ReadAll(object)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	for _, off := range []int64{0, 1, chunk - 1, chunk, chunk + 1, 10<<10 - 1} {
		buf := make([]byte, 100)
		n, err := object.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			t.Fatalf("off %d: %v", off, err)
		}
		if !bytes.Equal(buf[:n], whole[off:off+int64(n)]) {
			t.Fatalf("off %d: ReadAt differs from the whole", off)
		}

		if at, err := object.Seek(off, io.SeekStart); err != nil || at != off {
			t.Fatalf("seek to %d: %d, %v", off, at, err)
		}
		read := make([]byte, 100)
		n, err = object.Read(read)
		if err != nil && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(read[:n], whole[off:off+int64(n)]) {
			t.Fatalf("off %d: Read after Seek differs", off)
		}
	}

	if _, err := object.Seek(-1, io.SeekStart); err == nil {
		t.Fatal("a seek before the start was allowed")
	}
	if at, err := object.Seek(0, io.SeekEnd); err != nil || at != 10<<10 {
		t.Fatalf("seek to the end: %d, %v", at, err)
	}
}

// Every seed in every tbsim database means these bytes. The generator is
// math/rand/v2's ChaCha8, which is fixed by its own definition, but a
// toolchain that changed it would quietly turn every stored seed into
// different bytes -- and so into a block that no longer hashes to its name.
// This vector fails loudly instead.
func TestGoldenVector(t *testing.T) {
	block := Bytes(0x0123456789ABCDEF, 64)

	// The seed, little endian, then the stream it keys.
	const want = "efcdab8967452301" + "74efa0c3358c4a3dfb51ff4abd7d44a42d9ddccff5b299bdb6e43764e4288d88f4c4fc77603a3e7bddee6c9346f96162e5dac7a01de5cbb8"

	if got := hex.EncodeToString(block); got != want {
		t.Fatalf("the generator changed:\n got  %s\n want %s", got, want)
	}
}

// Garage's own hash shape, from a vector it is easy to check by hand:
// blake2b-512 of the empty input, cut to 32 bytes.
func TestBlockName(t *testing.T) {
	const emptyBlake2b512 = "786a02f742015903c6c6fd852552d272912f4740e15847618a86e217f71f5419"
	if got := BlockName(nil); got != emptyBlake2b512 {
		t.Fatalf("BlockName(nil) is %s", got)
	}
}

func BenchmarkFill(b *testing.B) {
	buf := make([]byte, 128<<10)
	b.SetBytes(int64(len(buf)))
	for i := 0; b.Loop(); i++ {
		Fill(buf, uint64(i), 0)
	}
}
