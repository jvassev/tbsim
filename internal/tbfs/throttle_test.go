package tbfs

import (
	"context"
	"testing"
	"time"
)

// move pushes total bytes through the throttle in op-sized pieces, half as
// reads and half as writes, and says how long it took.
func move(t *testing.T, throttle *Throttle, total int64, op int) time.Duration {
	t.Helper()

	ctx := context.Background()
	start := time.Now()
	for moved := int64(0); moved < total; moved += int64(op) {
		var errno = throttle.Read(ctx, Op{Size: op})
		if moved%int64(2*op) == 0 {
			errno = throttle.Write(ctx, Op{Size: op})
		}
		if errno != 0 {
			t.Fatalf("throttle returned %v", errno)
		}
	}
	return time.Since(start)
}

func TestThrottleHoldsTheRate(t *testing.T) {
	const speed = 2 << 20
	throttle, err := NewThrottle(speed, 1<<20)
	if err != nil {
		t.Fatalf("new throttle: %v", err)
	}

	// The first burst, a second of traffic, goes free; the rest is paid for.
	took := move(t, throttle, 3<<20, 64<<10)

	if took < 400*time.Millisecond {
		t.Fatalf("3 MiB at 2 MiB/s took %v, too fast to have been held", took)
	}
	if took > 3*time.Second {
		t.Fatalf("3 MiB at 2 MiB/s took %v, far longer than the rate asks", took)
	}
}

// Reads and writes share the bucket, as they share a disk.
func TestThrottleIsShared(t *testing.T) {
	const speed = 4 << 20
	reads, err := NewThrottle(speed, 1<<20)
	if err != nil {
		t.Fatalf("new throttle: %v", err)
	}

	ctx := context.Background()

	// Spend the burst on writes, then time a read that must wait for it.
	if errno := reads.Write(ctx, Op{Size: speed}); errno != 0 {
		t.Fatalf("write: %v", errno)
	}

	start := time.Now()
	if errno := reads.Read(ctx, Op{Size: 1 << 20}); errno != 0 {
		t.Fatalf("read: %v", errno)
	}
	took := time.Since(start)

	if took < 150*time.Millisecond {
		t.Fatalf("a read after the burst was spent on writes took %v", took)
	}
}

func TestThrottlePassesNothing(t *testing.T) {
	throttle, err := NewThrottle(1<<20, 1<<20)
	if err != nil {
		t.Fatalf("new throttle: %v", err)
	}
	if errno := throttle.Read(context.Background(), Op{Size: 0}); errno != 0 {
		t.Fatalf("a read of nothing returned %v", errno)
	}
}

// A request bigger than a second of traffic must still get through.
func TestThrottleLetsALargeRequestThrough(t *testing.T) {
	throttle, err := NewThrottle(64<<10, 1<<20)
	if err != nil {
		t.Fatalf("new throttle: %v", err)
	}

	done := make(chan uint32, 1)
	go func() {
		done <- uint32(throttle.Read(context.Background(), Op{Size: 1 << 20}))
	}()

	select {
	case errno := <-done:
		if errno != 0 {
			t.Fatalf("a 1 MiB read at 64 KiB/s returned %v", errno)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a 1 MiB read at 64 KiB/s never came back")
	}
}

func TestThrottleRejectsNoSpeed(t *testing.T) {
	if _, err := NewThrottle(0, 1<<20); err == nil {
		t.Fatal("a speed of 0 was accepted")
	}
}

// A cancelled request must not leave the handler waiting.
func TestThrottleGivesUpWhenTheRequestDoes(t *testing.T) {
	throttle, err := NewThrottle(64<<10, 1<<20)
	if err != nil {
		t.Fatalf("new throttle: %v", err)
	}

	// Spend the burst, so the next request must wait a long time.
	if errno := throttle.Read(context.Background(), Op{Size: 1 << 20}); errno != 0 {
		t.Fatalf("read: %v", errno)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if errno := throttle.Read(ctx, Op{Size: 1 << 20}); errno == 0 {
		t.Fatal("a cancelled read was let through")
	}
}
