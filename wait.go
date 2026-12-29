package rail0

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

const (
	// DefaultWaitTimeout and DefaultWaitInterval are what a zero WaitOptions means.
	DefaultWaitTimeout  = 300 * time.Second
	DefaultWaitInterval = 3 * time.Second
)

// WaitOptions tunes Payments.WaitUntilSettled and Payouts.WaitUntilSettled. A zero field
// takes its default; a negative one is refused.
type WaitOptions struct {
	// Timeout is how long to wait in all. Default: DefaultWaitTimeout.
	Timeout time.Duration
	// Interval is the pause between two reads. Default: DefaultWaitInterval.
	Interval time.Duration
}

// WaitTimeoutError is returned when the wait ended before the payment or payout settled.
// The operation MAY STILL COMPLETE: read the record again later, and do not repeat the
// operation on the strength of this error.
type WaitTimeoutError struct {
	// ID is the payment's or payout's id, as given.
	ID string
	// Timeout is how long the wait lasted.
	Timeout time.Duration
	// Payment or Payout is the last record read, the one the wait was for; both are nil
	// when no read succeeded.
	Payment *Payment
	Payout  *Payout
	// LastErr is the error of the last read when that read failed. Not unwrapped: it is
	// about reading the record, not about the operation.
	LastErr error
}

func (e *WaitTimeoutError) Error() string {
	msg := fmt.Sprintf("rail0: %s had not settled after %s; the operation may still complete", e.ID, e.Timeout)
	if e.LastErr != nil {
		msg += fmt.Sprintf(" (the last read failed: %v)", e.LastErr)
	}
	return msg
}

// polledPayment is a Payment whose in_flight can be told apart from an absent one: read
// as false, a missing field would end the wait as settled.
type polledPayment struct {
	Payment
	InFlight *bool `json:"in_flight"`
}

// pollUntil reads a record at once and then every interval until settled accepts it. A
// read that fails for a network error, a 429 (whose Retry-After is honoured) or a 5xx is
// tolerated until the deadline; any other error ends the wait. The deadline also bounds a
// read in progress. timedOut builds the error from the last record (nil if none).
func pollUntil[T any](ctx context.Context, opts []WaitOptions, read func(context.Context) (*T, error),
	settled func(*T) bool, timedOut func(last *T, timeout time.Duration, lastErr error) error) (*T, error) {
	timeout, interval := DefaultWaitTimeout, DefaultWaitInterval
	if len(opts) > 0 {
		o := opts[0]
		if o.Timeout < 0 || o.Interval < 0 {
			return nil, errors.New("rail0: WaitOptions: Timeout and Interval must be positive")
		}
		if o.Timeout > 0 {
			timeout = o.Timeout
		}
		if o.Interval > 0 {
			interval = o.Interval
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var last *T
	var lastErr error
	for {
		delay := interval
		rec, err := read(waitCtx)
		if err == nil {
			if settled(rec) {
				return rec, nil
			}
			last, lastErr = rec, nil
		} else if waitCtx.Err() == nil {
			if !transientRead(err) {
				return nil, err
			}
			lastErr = err
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				delay = max(delay, apiErr.RetryAfter)
			}
		}

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-waitCtx.Done():
			timer.Stop()
		}
		// The caller's own cancellation or deadline is its error, not a wait timeout.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if waitCtx.Err() != nil {
			return nil, timedOut(last, timeout, lastErr)
		}
	}
}

// transientRead reports whether a failed read says nothing about the record: a network
// failure (every one is a *url.Error, a lost body included), a 429 or a 5xx.
func transientRead(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500
	}
	var netErr *url.Error
	return errors.As(err, &netErr)
}
