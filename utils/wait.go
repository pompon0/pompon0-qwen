package utils

import (
	"context"
	"encoding"
	"errors"
	"sync/atomic"
	"time"
)

// IgnoreCancel returns nil if the error is context.Canceled, err otherwise.
func IgnoreCancel(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// WithDeadline executes a function with a deadline.
// If deadline is none, it executes the function without a deadline.
func WithDeadline(ctx context.Context, md Option[time.Time], f func(ctx context.Context) error) error {
	d, ok := md.Get()
	if !ok {
		return f(ctx)
	}
	ctx, cancel := context.WithDeadline(ctx, d)
	defer cancel()
	return f(ctx)
}

// WithTimeout executes a function with a timeout.
func WithTimeout(ctx context.Context, d time.Duration, f func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return f(ctx)
}

// WithOptTimeout executes a function with a timeout.
func WithOptTimeout(ctx context.Context, d Option[time.Duration], f func(ctx context.Context) error) error {
	if d, ok := d.Get(); ok {
		return WithTimeout(ctx, d, f)
	}
	return f(ctx)
}

// WithTimeout1 executes a function with a timeout.
func WithTimeout1[R any](ctx context.Context, d time.Duration, f func(ctx context.Context) (R, error)) (R, error) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return f(ctx)
}

// WithOptTimeout1 executes a function with a timeout.
func WithOptTimeout1[R any](ctx context.Context, d Option[time.Duration], f func(ctx context.Context) (R, error)) (R, error) {
	if d, ok := d.Get(); ok {
		return WithTimeout1(ctx, d, f)
	}
	return f(ctx)
}

// Sleep sleeps for a duration or until the context is canceled.
func Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// SleepUntil sleeps until deadline t or until the context is canceled.
func SleepUntil(ctx context.Context, t time.Time) error {
	return Sleep(ctx, time.Until(t))
}

// Duration is a wrapper type around time.Duration that supports JSON marshaling/unmarshaling.
// nolint:recvcheck
type Duration time.Duration

// MarshalText implements json.TextMarshaler interface to convert Duration to JSON string.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// UnmarshalText implements json.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	tmp, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(tmp)
	return nil
}

var _ encoding.TextMarshaler = Zero[Duration]()
var _ encoding.TextUnmarshaler = (*Duration)(nil)

// Duration returns the underlying time.Duration value.
func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

// Seconds returns the underlying time.Duration value in seconds.
func (d Duration) Seconds() float64 {
	return time.Duration(d).Seconds()
}

// Once is an idempotent signal.
type Once struct {
	_    NoCopy
	ch   chan struct{}
	done atomic.Bool
}

func NewOnce() (o Once) {
	o.ch = make(chan struct{})
	return
}

func (o *Once) Send() {
	if o.done.Swap(true) {
		return
	}
	close(o.ch)
}

func (o *Once) Recv(ctx context.Context) error {
	_, _, err := RecvOrClosed(ctx, o.ch)
	return err
}
