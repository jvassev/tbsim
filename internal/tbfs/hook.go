package tbfs

import (
	"context"
	"syscall"
)

// An Op is one data operation, for a Hook to decide about.
type Op struct {
	// Name is the entry's name, which for a block is its hash.
	Name string

	// ID is the entry's row in the store.
	ID int64

	Off  int64
	Size int
}

// A Hook sees every read and write before it happens. It can wait, and it can
// fail: a non-zero errno goes to the caller and the operation does not run.
// Latency and failure injection belong here; Throttle is one already.
//
// The context is the request's, so a hook that waits is interrupted when the
// kernel gives up on the request.
type Hook interface {
	Read(context.Context, Op) syscall.Errno
	Write(context.Context, Op) syscall.Errno
}

// Nop neither waits nor fails. It is the default.
type Nop struct{}

// Read lets the read through.
func (Nop) Read(context.Context, Op) syscall.Errno {
	return 0
}

// Write lets the write through.
func (Nop) Write(context.Context, Op) syscall.Errno {
	return 0
}
