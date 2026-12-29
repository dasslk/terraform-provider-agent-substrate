package client

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Delays between attempts. Variables so that tests need not wait.
var (
	BaseDelay    = 500 * time.Millisecond
	MaxDelay     = 10 * time.Second
	PollInterval = 3 * time.Second
)

// unavailableAttempts bounds the attempts while the server cannot be reached,
// so that a wrong endpoint or CA is reported soon.
const unavailableAttempts = 5

// Sleep waits for d or until ctx ends, and reports whether d has passed.
func Sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// backoff is the delay before attempt n+1 (n starts at 0): exponential, with
// jitter so that two writers do not stay in step.
func backoff(n int) time.Duration {
	d := MaxDelay
	if n < 16 {
		d = min(MaxDelay, BaseDelay<<n)
	}
	return d/2 + rand.N(d/2+1)
}

// ErrAgain makes Retry call its function again, like an Aborted error does.
var ErrAgain = errors.New("not ready yet")

// Retry calls f until it succeeds, fails for good, or ctx ends. It repeats on
// Aborted and ErrAgain without limit, and on Unavailable a few times. f must
// read the object again each time, and be safe to repeat.
func Retry(ctx context.Context, f func(context.Context) error) error {
	unavailable := 0
	for n := 0; ; n++ {
		err := f(ctx)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, ErrAgain), Code(err) == codes.Aborted:
		case Code(err) == codes.Unavailable:
			if unavailable++; unavailable >= unavailableAttempts {
				return err
			}
		default:
			return err
		}
		if !Sleep(ctx, backoff(n)) {
			return fmt.Errorf("gave up after %d attempts (%w); last error: %w", n+1, ctx.Err(), err)
		}
	}
}

// Read calls f, which must only read, and repeats it as Retry does.
func Read[T any](ctx context.Context, f func(context.Context) (T, error)) (T, error) {
	var out T
	err := Retry(ctx, func(ctx context.Context) (err error) {
		out, err = f(ctx)
		return err
	})
	return out, err
}

// Code is the gRPC code of err, also of a wrapped one. codes.OK for nil,
// codes.Unknown for an error that did not come from the server.
func Code(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	var s interface{ GRPCStatus() *status.Status }
	if errors.As(err, &s) {
		return s.GRPCStatus().Code()
	}
	return codes.Unknown
}

// Describe renders err for a person: the server's own message after its code,
// without gRPC's framing.
func Describe(err error) string {
	if s, ok := err.(interface{ GRPCStatus() *status.Status }); ok { //nolint:errorlint // a wrapped status keeps its context
		return fmt.Sprintf("%s: %s", s.GRPCStatus().Code(), s.GRPCStatus().Message())
	}
	return err.Error()
}
