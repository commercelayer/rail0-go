package rail0

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// scripted answers each request with the next entry, repeating the last one.
func scripted(t *testing.T, answers ...func(w http.ResponseWriter)) (*Client, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answers[min(int(n.Add(1)), len(answers))-1](w)
	}))
	t.Cleanup(srv.Close)
	// A connection per request: net/http resends a GET by itself on a reused one that closed.
	return NewClient(ClientOptions{BaseURL: srv.URL, Transport: &http.Transport{DisableKeepAlives: true}}), &n
}

func answer(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func hangUp(http.ResponseWriter) { panic(http.ErrAbortHandler) }

var fast = WaitOptions{Timeout: 5 * time.Second, Interval: time.Millisecond}

func TestWaitUntilSettled(t *testing.T) {
	ctx := context.Background()
	c, n := scripted(t,
		answer(200, `{"id":"p1","in_flight":true,"status":"signed"}`),
		hangUp,
		answer(502, ``),
		answer(429, `{"code":"rate_limited"}`),
		answer(200, `{"id":"p1","in_flight":false,"status":"signed","last_error_code":"dropped"}`))
	p, err := c.Payments.WaitUntilSettled(ctx, "p1", fast)
	if err != nil || p.InFlight || p.Status != "signed" || p.LastErrorCode != "dropped" || n.Load() != 5 {
		t.Errorf("payment = %+v, err = %v, reads = %d", p, err, n.Load())
	}

	for _, status := range []string{"confirmed", "failed"} {
		c, n = scripted(t, answer(200, `{"id":"po1","status":"pending"}`), answer(200, `{"id":"po1","status":"submitted"}`),
			answer(200, `{"id":"po1","status":"`+status+`"}`))
		po, err := c.Payouts.WaitUntilSettled(ctx, "po1", fast)
		if err != nil || po.Status != status || n.Load() != 3 {
			t.Errorf("payout = %+v, err = %v, reads = %d", po, err, n.Load())
		}
	}
}

// The first read is immediate, with the default options too.
func TestWaitReadsAtOnce(t *testing.T) {
	c, _ := scripted(t, answer(200, `{"id":"p1","in_flight":false}`))
	start := time.Now()
	if _, err := c.Payments.WaitUntilSettled(context.Background(), "p1"); err != nil || time.Since(start) > time.Second {
		t.Errorf("err = %v after %s", err, time.Since(start))
	}
}

func TestWaitTimeout(t *testing.T) {
	ctx := context.Background()
	c, _ := scripted(t, answer(200, `{"id":"p1","in_flight":true,"status":"signed"}`), answer(503, ``))
	_, err := c.Payments.WaitUntilSettled(ctx, "p1", WaitOptions{Timeout: 60 * time.Millisecond, Interval: 20 * time.Millisecond})
	var te *WaitTimeoutError
	if !errors.As(err, &te) || te.ID != "p1" || te.Payment == nil || te.Payment.Status != "signed" || !te.Payment.InFlight || te.LastErr == nil {
		t.Fatalf("err = %+v", err)
	}
	if !strings.Contains(err.Error(), "may still complete") {
		t.Errorf("message = %v", err)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		t.Error("a wait timeout reads as an API refusal")
	}

	// Neither a long interval, nor a long Retry-After, nor a read that hangs outlasts it.
	for name, answers := range map[string]func(http.ResponseWriter){
		"interval": answer(200, `{"id":"po1","status":"submitted"}`),
		"retry-after": func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(429)
		},
		"read": func(http.ResponseWriter) { time.Sleep(500 * time.Millisecond) },
	} {
		c, n := scripted(t, answers)
		start := time.Now()
		_, err := c.Payouts.WaitUntilSettled(ctx, "po1", WaitOptions{Timeout: 50 * time.Millisecond, Interval: time.Minute})
		if !errors.As(err, &te) || time.Since(start) > 400*time.Millisecond || n.Load() != 1 {
			t.Errorf("%s: err = %v after %s and %d reads", name, err, time.Since(start), n.Load())
		}
	}
}

// Retry-After stretches the pause beyond the interval.
func TestWaitHonoursRetryAfter(t *testing.T) {
	c, _ := scripted(t, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(429)
	}, answer(200, `{"id":"p1","in_flight":false}`))
	start := time.Now()
	if _, err := c.Payments.WaitUntilSettled(context.Background(), "p1", fast); err != nil || time.Since(start) < time.Second {
		t.Errorf("err = %v after %s, want at least 1s", err, time.Since(start))
	}
}

func TestWaitStopsAtOnce(t *testing.T) {
	ctx := context.Background()
	c, n := scripted(t, answer(404, `{"code":"not_found"}`))
	var apiErr *APIError
	if _, err := c.Payments.WaitUntilSettled(ctx, "p1", fast); !errors.As(err, &apiErr) || apiErr.Status != 404 || n.Load() != 1 {
		t.Errorf("404: err = %v after %d reads", err, n.Load())
	}

	// Without in_flight the payment must not read as settled.
	c, n = scripted(t, answer(200, `{"id":"p1","status":"signed"}`))
	var ue *UnexpectedResponseError
	if _, err := c.Payments.WaitUntilSettled(ctx, "p1", fast); !errors.As(err, &ue) || n.Load() != 1 {
		t.Errorf("no in_flight: err = %v after %d reads", err, n.Load())
	}

	c, _ = scripted(t, answer(200, `{"id":"p1","in_flight":true}`))
	cancelled, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := c.Payments.WaitUntilSettled(cancelled, "p1", fast); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("caller's context: err = %v", err)
	}

	c, n = scripted(t, answer(200, `{"id":"p1","in_flight":false}`))
	for _, o := range []WaitOptions{{Timeout: -1}, {Interval: -1}} {
		if _, err := c.Payments.WaitUntilSettled(ctx, "p1", o); err == nil || n.Load() != 0 {
			t.Errorf("%+v was accepted", o)
		}
	}
}
