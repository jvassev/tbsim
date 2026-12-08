// tbfill fills a Garage cluster with objects a tbsim mount can keep for
// nothing: every block of every object carries the seed that makes it.
//
// Garage cuts an object into block_size blocks, so -block-size must be the one
// Garage is configured with. Get that wrong and the blocks land across the
// pieces tbfill made, none of them is the bytes its seed makes, and every one
// is stored for real.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/jvassev/tbsim/internal/seeded"
	"github.com/jvassev/tbsim/internal/size"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "tbfill: %v\n", err)
		os.Exit(1)
	}
}

type options struct {
	to       string // a directory to lay blocks down in, instead of a bucket
	bucket   string
	prefix   string
	objects  int64
	from     int64
	size     int64
	chunk    int64
	part     int64
	verify   bool
	parallel int
}

func run() error {
	to := flag.String("to", "", "lay the blocks straight into this directory, as Garage would, instead of putting objects: for timing a mount with no cluster")
	endpoint := flag.String("endpoint", "", "the S3 endpoint, as host or host:port (required unless -to)")
	bucket := flag.String("bucket", "", "the bucket to fill (required unless -to)")
	accessKey := flag.String("access-key", os.Getenv("AWS_ACCESS_KEY_ID"), "defaults to AWS_ACCESS_KEY_ID")
	secretKey := flag.String("secret-key", os.Getenv("AWS_SECRET_ACCESS_KEY"), "defaults to AWS_SECRET_ACCESS_KEY")
	region := flag.String("region", "us-east-1", "the region to sign for")
	insecure := flag.Bool("insecure", true, "talk plain HTTP, which is how a Garage node is reached; -insecure=false for TLS")
	prefix := flag.String("prefix", "tbsim/", "what every object's key starts with")
	objects := flag.Int64("objects", 100, "how many objects to put")
	from := flag.Int64("from", 0, "the first object's number, to carry on where a run left off without repeating a seed")
	objectSize := flag.String("size", "64MiB", "how big each object is")
	blockSize := flag.String("block-size", "4MiB", "Garage's block_size, where it cuts an object into blocks")
	part := flag.String("part", "", "the multipart part size; one part per object when empty")
	verify := flag.Bool("verify", false, "read every object back and compare it")
	parallel := flag.Int("parallel", 8, "how many objects to put at once")
	flag.Parse()

	if *to == "" && (*endpoint == "" || *bucket == "") {
		flag.Usage()
		return errors.New("-endpoint and -bucket are required, or -to")
	}

	objectBytes, err := size.Parse(*objectSize)
	if err != nil {
		return fmt.Errorf("-size: %w", err)
	}
	blockSizeBytes, err := size.Parse(*blockSize)
	if err != nil {
		return fmt.Errorf("-block-size: %w", err)
	}
	if objectBytes < 1 {
		return errors.New("-size must be at least 1 byte")
	}
	if blockSizeBytes < seeded.SeedLen {
		return errors.New("-block-size is smaller than a seed")
	}

	wanted := objectBytes
	if *part != "" {
		wanted, err = size.Parse(*part)
		if err != nil {
			return fmt.Errorf("-part: %w", err)
		}
	}

	partBytes, err := partSize(wanted, blockSizeBytes)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	var client *minio.Client
	if *to == "" {
		if *accessKey == "" || *secretKey == "" {
			return errors.New("no credentials: pass -access-key and -secret-key, or set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY")
		}
		client, err = minio.New(*endpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(*accessKey, *secretKey, ""),
			Secure: !*insecure,
			Region: *region,
		})
		if err != nil {
			return fmt.Errorf("client: %w", err)
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	opts := options{
		to:       *to,
		bucket:   *bucket,
		prefix:   *prefix,
		objects:  *objects,
		from:     *from,
		size:     objectBytes,
		chunk:    blockSizeBytes,
		part:     partBytes,
		verify:   *verify,
		parallel: *parallel,
	}

	blocks := (objectBytes + blockSizeBytes - 1) / blockSizeBytes
	where := opts.bucket
	if opts.to != "" {
		where = opts.to
	}
	log.Info("filling",
		"where", where,
		"objects", opts.objects,
		"size", opts.size,
		"chunk", opts.chunk,
		"part", opts.part,
		"blocks-per-object", blocks,
		"blocks-in-all", blocks*opts.objects,
	)

	return fill(ctx, client, log, opts)
}

func roundUp(n int64, to int64) int64 {
	return ((n + to - 1) / to) * to
}

// s3MinPart is the smallest part S3 takes, which the client enforces.
const s3MinPart = 5 << 20

// partSize is the part size to upload with: a whole number of blocks, at least
// what S3 takes, and at least what was asked for. A part that is not a whole
// number of blocks would put one of Garage's blocks across two of the pieces
// tbfill made, so that block is the bytes of no seed at all and gets stored
// for real.
//
// One part holds the whole object by default, so Garage cuts it only at the
// block size.
func partSize(wanted int64, blockSize int64) (int64, error) {
	if blockSize < 1 {
		return 0, errors.New("the block size must be at least 1 byte")
	}

	part := roundUp(wanted, blockSize)
	if part < s3MinPart {
		part = roundUp(s3MinPart, blockSize)
	}

	if part%blockSize != 0 {
		return 0, fmt.Errorf("a part of %d bytes is not a whole number of blocks of %d", part, blockSize)
	}
	return part, nil
}

func fill(ctx context.Context, client *minio.Client, log *slog.Logger, opts options) error {
	var done atomic.Int64
	var bytes atomic.Int64
	var failed atomic.Int64

	numbers := make(chan int64)
	go func() {
		defer close(numbers)
		for i := int64(0); i < opts.objects; i++ {
			select {
			case numbers <- opts.from + i:
			case <-ctx.Done():
				return
			}
		}
	}()

	start := time.Now()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	stopReporting := make(chan struct{})
	go func() {
		for {
			select {
			case <-ticker.C:
				elapsed := time.Since(start).Seconds()
				log.Info("progress",
					"objects", done.Load(),
					"objects-per-second", fmt.Sprintf("%.1f", float64(done.Load())/elapsed),
					"mib-per-second", fmt.Sprintf("%.1f", float64(bytes.Load())/elapsed/(1<<20)),
				)
			case <-stopReporting:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	var wait sync.WaitGroup
	for worker := 0; worker < opts.parallel; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for number := range numbers {
				if err := one(ctx, client, opts, number); err != nil {
					if ctx.Err() != nil {
						return
					}
					failed.Add(1)
					log.Error("put", "object", number, "err", err)
					continue
				}
				done.Add(1)
				bytes.Add(opts.size)
			}
		}()
	}
	wait.Wait()
	close(stopReporting)

	elapsed := time.Since(start).Seconds()
	log.Info("filled",
		"objects", done.Load(),
		"failed", failed.Load(),
		"seconds", fmt.Sprintf("%.1f", elapsed),
		"mib-per-second", fmt.Sprintf("%.1f", float64(bytes.Load())/elapsed/(1<<20)),
	)
	if failed.Load() > 0 {
		return fmt.Errorf("%d objects failed", failed.Load())
	}
	return ctx.Err()
}

// one puts an object, or lays its blocks down.
func one(ctx context.Context, client *minio.Client, opts options, number int64) error {
	if opts.to != "" {
		return layDown(opts, number)
	}
	return put(ctx, client, opts, number)
}

// layDown writes an object's blocks where Garage would put them, by the name
// Garage would give them: a temporary name, then a rename.
func layDown(opts options, number int64) error {
	object, err := seeded.NewObject(uint64(number), opts.size, opts.chunk)
	if err != nil {
		return err
	}

	for j := int64(0); j < object.Pieces(); j++ {
		content := object.Piece(j)
		name := seeded.BlockName(content)

		dir := filepath.Join(opts.to, name[0:2], name[2:4])
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}

		tmp := filepath.Join(dir, fmt.Sprintf("%s.tmp%08x", name, number))
		if err := os.WriteFile(tmp, content, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", tmp, err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("rename %s: %w", tmp, err)
		}
	}
	return nil
}

func key(opts options, number int64) string {
	return fmt.Sprintf("%s%012d", opts.prefix, number)
}

func put(ctx context.Context, client *minio.Client, opts options, number int64) error {
	body, err := seeded.NewObject(uint64(number), opts.size, opts.chunk)
	if err != nil {
		return err
	}

	_, err = client.PutObject(ctx, opts.bucket, key(opts, number), body, opts.size, minio.PutObjectOptions{
		ContentType: "application/octet-stream",
		PartSize:    uint64(opts.part),
	})
	if err != nil {
		return err
	}

	if !opts.verify {
		return nil
	}
	return check(ctx, client, opts, number)
}

// check reads an object back and compares it with what its seeds make. It is
// the whole design in one call: if this passes against a tbsim mount, the
// blocks hashed, Garage served them, and nothing was stored.
func check(ctx context.Context, client *minio.Client, opts options, number int64) error {
	remote, err := client.GetObject(ctx, opts.bucket, key(opts, number), minio.GetObjectOptions{})
	if err != nil {
		return err
	}
	defer remote.Close()

	want, err := seeded.NewObject(uint64(number), opts.size, opts.chunk)
	if err != nil {
		return err
	}

	const window = 1 << 20
	got := make([]byte, window)
	expected := make([]byte, window)
	at := int64(0)

	for {
		n, readErr := io.ReadFull(remote, got)
		if n > 0 {
			if _, err := io.ReadFull(want, expected[:n]); err != nil {
				return fmt.Errorf("generating at %d: %w", at, err)
			}
			for i := 0; i < n; i++ {
				if got[i] != expected[i] {
					return fmt.Errorf("object %d differs at byte %d", number, at+int64(i))
				}
			}
			at += int64(n)
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			break
		}
		if readErr != nil {
			return readErr
		}
	}

	if at != opts.size {
		return fmt.Errorf("object %d came back as %d bytes, want %d", number, at, opts.size)
	}
	return nil
}
