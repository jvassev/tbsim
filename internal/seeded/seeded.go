// Package seeded makes the bytes of a Garage block, and of an object, from a
// seed.
//
// A block is `seed || stream(seed)`: its first eight bytes are the seed, the
// rest a stream keyed by it. A block therefore carries what makes it, so tbsim
// keeps those eight bytes and throws the block away. What it serves later is
// byte for byte what was written, which is what lets the block hash as Garage
// says it must.
//
// An object is a row of blocks, each with a seed of its own, cut where Garage
// cuts: every chunk bytes, the last piece shorter. Garage's block j is then
// the object's piece j, exactly.
//
// The payload is a stream cipher's output, so it does not compress. Garage
// throws away a compressed copy that came out no smaller, which means a block
// of these bytes is always stored plain -- the one form it checks against its
// hash.
package seeded

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"

	"golang.org/x/crypto/blake2b"
)

// SeedLen is what a block spends on the seed it carries.
const SeedLen = 8

// BlockName is the name Garage files a block under: Blake2b-512 cut down to 32
// bytes, in hex. That is not Blake2b-256, which mixes the digest length into
// its own parameters and so gives different bytes (garage v2.6.0,
// src/util/data.rs, blake2sum).
func BlockName(content []byte) string {
	sum := blake2b.Sum512(content)
	return hex.EncodeToString(sum[:32])
}

// grain is how much of the stream one key covers. A read regenerates at most
// one grain more than it asks for, and a page is the smallest read there is.
const grain = 4096

// Fill writes the bytes of the block that seed makes, from off.
func Fill(dst []byte, seed uint64, off int64) {
	if off < 0 {
		return
	}

	n := 0
	if off < SeedLen {
		var head [SeedLen]byte
		binary.LittleEndian.PutUint64(head[:], seed)
		n = copy(dst, head[off:])
		off += int64(n)
	}
	if n == len(dst) {
		return
	}
	stream(dst[n:], seed, off-SeedLen)
}

// Bytes is a whole block: what an uploader writes, and what a test hashes.
func Bytes(seed uint64, size int64) []byte {
	out := make([]byte, size)
	Fill(out, seed, 0)
	return out
}

// stream writes the keyed stream from off, an offset in the stream rather than
// in the block.
func stream(dst []byte, seed uint64, off int64) {
	var buf [grain]byte
	for len(dst) > 0 {
		g := off / grain
		in := off % grain

		if in == 0 && len(dst) >= grain {
			fillGrain(seed, g, dst[:grain])
			dst = dst[grain:]
			off += grain
			continue
		}

		fillGrain(seed, g, buf[:])
		c := copy(dst, buf[in:])
		dst = dst[c:]
		off += int64(c)
	}
}

func fillGrain(seed uint64, g int64, dst []byte) {
	var in [16]byte
	binary.LittleEndian.PutUint64(in[0:8], seed)
	binary.LittleEndian.PutUint64(in[8:16], uint64(g))
	key := sha256.Sum256(in[:])

	// ChaCha8 fills dst completely and never fails.
	rand.NewChaCha8(key).Read(dst)
}

// BlockSeed is the seed of piece j of an object. Two pieces of two objects
// share a seed only by a collision in 2^64, which 25 million blocks do not
// reach.
func BlockSeed(object uint64, piece int64) uint64 {
	x := object*0x9E3779B97F4A7C15 + uint64(piece)*0xBF58476D1CE4E5B9
	x ^= x >> 30
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x
}

// An Object is the bytes of one object: its pieces in a row, each a block.
//
// It is an io.ReadSeeker and an io.ReaderAt, which is what lets an S3 client
// retry a failed upload, and read parts at an offset, without the bytes being
// held anywhere.
type Object struct {
	object uint64
	size   int64
	chunk  int64
	off    int64
}

var (
	_ io.ReadSeeker = (*Object)(nil)
	_ io.ReaderAt   = (*Object)(nil)
)

// NewObject reads an object of size bytes, cut into pieces of chunk bytes.
// chunk must be Garage's block_size, or the pieces will not land where Garage
// cuts and no block will hash as it should.
func NewObject(object uint64, size int64, chunk int64) (*Object, error) {
	if size < 0 {
		return nil, errors.New("seeded: negative size")
	}
	if chunk < SeedLen {
		return nil, errors.New("seeded: chunk is smaller than a seed")
	}
	return &Object{
		object: object,
		size:   size,
		chunk:  chunk,
	}, nil
}

// Size is how many bytes the object holds.
func (o *Object) Size() int64 {
	return o.size
}

// Pieces is how many blocks the object becomes.
func (o *Object) Pieces() int64 {
	return (o.size + o.chunk - 1) / o.chunk
}

// PieceLen is how many bytes piece j holds; the last one is shorter.
func (o *Object) PieceLen(j int64) int64 {
	rest := o.size - j*o.chunk
	if rest < o.chunk {
		return rest
	}
	return o.chunk
}

// Piece is the whole of piece j: one of Garage's blocks.
func (o *Object) Piece(j int64) []byte {
	return Bytes(BlockSeed(o.object, j), o.PieceLen(j))
}

// Read gives the object's bytes in order, never crossing a piece.
func (o *Object) Read(p []byte) (int, error) {
	n, err := o.ReadAt(p, o.off)
	o.off += int64(n)
	return n, err
}

// ReadAt fills p from off, never crossing a piece, as io.ReaderAt allows.
func (o *Object) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("seeded: negative offset")
	}
	if off >= o.size {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}

	piece := off / o.chunk
	inPiece := off % o.chunk

	want := o.PieceLen(piece) - inPiece
	if rest := int64(len(p)); rest < want {
		want = rest
	}

	Fill(p[:want], BlockSeed(o.object, piece), inPiece)
	return int(want), nil
}

// Seek moves the reader, so a failed upload can be sent again.
func (o *Object) Seek(offset int64, whence int) (int64, error) {
	next := offset
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = o.off + offset
	case io.SeekEnd:
		next = o.size + offset
	default:
		return 0, fmt.Errorf("seeded: unknown whence %d", whence)
	}

	if next < 0 {
		return 0, errors.New("seeded: seek before the start")
	}
	o.off = next
	return next, nil
}
