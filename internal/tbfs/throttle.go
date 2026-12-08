package tbfs

import (
	"context"
	"errors"
	"syscall"

	"golang.org/x/time/rate"
)

// A Throttle holds the mount to a number of bytes a second. One bucket covers
// the whole mount, so reads and writes compete for it, as they do for a disk
// and the port in front of it.
//
// It is a Hook, so it composes with whatever else watches the data path.
type Throttle struct {
	limiter *rate.Limiter
}

var _ = (Hook)((*Throttle)(nil))

// NewThrottle holds traffic to speed bytes a second. largest is the biggest
// single request to expect -- the mount's MaxWrite -- because the limiter
// cannot hand out more than its burst at once, so a slow mount must still let
// one request through.
func NewThrottle(speed float64, largest int64) (*Throttle, error) {
	if speed <= 0 {
		return nil, errors.New("tbfs: speed must be more than nothing")
	}

	burst := int64(speed)
	if burst < largest {
		burst = largest
	}
	return &Throttle{limiter: rate.NewLimiter(rate.Limit(speed), int(burst))}, nil
}

// Read waits for the bytes a read wants.
func (t *Throttle) Read(ctx context.Context, op Op) syscall.Errno {
	return t.wait(ctx, op.Size)
}

// Write waits for the bytes a write brings.
func (t *Throttle) Write(ctx context.Context, op Op) syscall.Errno {
	return t.wait(ctx, op.Size)
}

func (t *Throttle) wait(ctx context.Context, size int) syscall.Errno {
	if size < 1 {
		return 0
	}
	if err := t.limiter.WaitN(ctx, size); err != nil {
		// The only way this fails is a cancelled request, which the kernel
		// asked for.
		return syscall.EINTR
	}
	return 0
}
