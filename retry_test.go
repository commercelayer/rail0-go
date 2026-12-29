package rail0

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A connection cut without an answer says nothing about whether the request was carried
// out: only a read is sent again, and only within MaxRetries.
func TestNetworkErrorsAreRetriedForReadsOnly(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		opts         ClientOptions
		reads, sends int
	}{
		{"defaults", ClientOptions{}, 1, 1},
		{"RetryOn429 alone", ClientOptions{RetryOn429: true}, 1, 1},
		{"MaxRetries", ClientOptions{MaxRetries: 2}, 3, 1},
		{"both", ClientOptions{MaxRetries: 2, RetryOn429: true}, 3, 1},
	} {
		hits := map[string]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			hits[r.Method]++
			panic(http.ErrAbortHandler)
		}))
		tc.opts.BaseURL, tc.opts.RetryDelay = srv.URL, time.Millisecond
		// A connection of its own per request: net/http resends a GET by itself when a
		// REUSED connection turns out closed.
		tc.opts.Transport = &http.Transport{DisableKeepAlives: true}
		c := NewClient(tc.opts)
		_, _ = c.Payments.Get(ctx, "p1")
		_, _ = c.Payments.Create(ctx, CreatePaymentRequest{}, "key")
		_, _ = c.Webhooks.RotateSecret(ctx, "w1")
		_, _ = c.Accounts.Update(ctx, "a1", UpdateAccountRequest{})
		_ = c.Webhooks.Delete(ctx, "w1")
		srv.Close()
		for method, want := range map[string]int{"GET": tc.reads, "POST": tc.sends, "PUT": tc.sends, "PATCH": tc.sends, "DELETE": tc.sends} {
			if hits[method] != want {
				t.Errorf("%s: %s sent %d times, want %d", tc.name, method, hits[method], want)
			}
		}
	}
}

// RetryOn429 on its own lends no retry to a lost body either, and still retries a 429.
func TestRetryOn429RetriesOnly429(t *testing.T) {
	ctx := context.Background()
	srv, n := cutServer(t, 1, 200, "", `[]`)
	if _, err := NewClient(ClientOptions{BaseURL: srv.URL, RetryOn429: true}).Payments.List(ctx); err == nil || n.Load() != 1 {
		t.Errorf("lost body: err = %v, requests = %d", err, n.Load())
	}

	hits := 0
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits++; hits == 1 {
			w.WriteHeader(429)
			return
		}
		_, _ = w.Write([]byte(`{"id":"p1"}`))
	}))
	defer limited.Close()
	c := NewClient(ClientOptions{BaseURL: limited.URL, RetryOn429: true, RetryDelay: time.Millisecond})
	if _, err := c.Payments.Create(ctx, CreatePaymentRequest{}); err != nil || hits != 2 {
		t.Errorf("429 on a write: err = %v, requests = %d", err, hits)
	}
}

// net/http turns a redirected PATCH, PUT or DELETE into a GET, whose 200 read as done.
func TestWritesRefuseRedirects(t *testing.T) {
	ctx := context.Background()
	for _, status := range []int{301, 302, 303, 307, 308} {
		var reached []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rest, ok := strings.CutPrefix(r.URL.Path, "/final"); ok {
				reached = append(reached, r.Method+" "+rest)
				_, _ = w.Write([]byte(`{"id":"x"}`))
				return
			}
			http.Redirect(w, r, "/final"+r.URL.Path, status)
		}))
		c := NewClient(ClientOptions{BaseURL: srv.URL, MaxRetries: 2, RetryDelay: time.Millisecond})
		off := false
		for name, call := range map[string]func() error{
			"POST":   func() error { _, err := c.Payments.Create(ctx, CreatePaymentRequest{}); return err },
			"PUT":    func() error { _, err := c.Webhooks.Disable(ctx, "w1"); return err },
			"PATCH":  func() error { _, err := c.Wallets.Update(ctx, "a", "w", UpdateWalletRequest{Active: &off}); return err },
			"DELETE": func() error { return c.Webhooks.Delete(ctx, "w1") },
		} {
			err := call()
			if !errors.Is(err, ErrRedirectRefused) || !strings.Contains(err.Error(), srv.URL+"/final/") {
				t.Errorf("%d %s: err = %v, want a refusal naming the target", status, name, err)
			}
		}
		if len(reached) != 0 {
			t.Errorf("%d: the target received %v", status, reached)
		}
		if p, err := c.Payments.Get(ctx, "p1"); err != nil || p.ID != "x" {
			t.Errorf("%d GET: %+v, %v", status, p, err)
		}
		srv.Close()
	}
}

func TestReadsStopAfterTenRedirects(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	if _, err := NewClient(ClientOptions{BaseURL: srv.URL}).Payments.Get(context.Background(), "p1"); err == nil || hits != 10 {
		t.Errorf("err = %v after %d requests", err, hits)
	}
}
