package rail0

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// cutServer answers with a 2xx and `sent` out of a body announced as longer, then closes
// the connection — for the first `cuts` requests; after those it answers `whole`.
func cutServer(t *testing.T, cuts int32, status int, sent, whole string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) > cuts {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, whole)
			return
		}
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, sent)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func wantNetworkError(t *testing.T, err error) {
	t.Helper()
	var ne net.Error
	if !errors.As(err, &ne) {
		t.Fatalf("err = %v (%T), want a network error", err, err)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		t.Errorf("a lost body must not read as an API error: %v", err)
	}
}

// The body of a 2xx cut after the headers, or part-way, is a failure — not an empty list.
func TestLostBodyIsNotAnEmptyResult(t *testing.T) {
	for name, sent := range map[string]string{"nothing arrived": "", "cut part-way": `[{"id":"p1"`} {
		t.Run(name, func(t *testing.T) {
			srv, _ := cutServer(t, 1, 200, sent, `[]`)
			out, err := NewClient(ClientOptions{BaseURL: srv.URL}).Payments.List(context.Background())
			if err == nil {
				t.Fatalf("List = %+v with no error", out)
			}
			wantNetworkError(t, err)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("err = %v, want it to wrap io.ErrUnexpectedEOF", err)
			}
		})
	}
}

// A complete but empty 200 is just as lost when a result is expected.
func TestEmptyBodyWhereAResultIsExpected(t *testing.T) {
	srv, _ := cutServer(t, 0, 200, "", "")
	if _, err := NewClient(ClientOptions{BaseURL: srv.URL}).Auth.GetNonce(context.Background()); err == nil {
		t.Fatal("an empty 200 was returned as a nonce")
	}
}

// A timeout while reading the body keeps its class, so callers testing Timeout() see it.
func TestBodyTimeoutIsATimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	_, err := NewClient(ClientOptions{BaseURL: srv.URL, Timeout: 50 * time.Millisecond}).Payments.List(context.Background())
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("err = %v, want a timeout", err)
	}
}

// A read is sent again within MaxRetries; a write never is, since its 2xx says the
// gateway already did it.
func TestLostBodyIsRetriedForReadsOnly(t *testing.T) {
	opts := func(u string) ClientOptions {
		return ClientOptions{BaseURL: u, MaxRetries: 2, RetryDelay: time.Millisecond}
	}
	srv, n := cutServer(t, 1, 200, "", `[{"id":"p1"}]`)
	out, err := NewClient(opts(srv.URL)).Payments.List(context.Background())
	if err != nil || len(out.Data) != 1 || n.Load() != 2 {
		t.Fatalf("read: out = %+v, err = %v, requests = %d; want the second answer", out, err, n.Load())
	}

	srv, n = cutServer(t, 1, 202, "", `{"id":"tx-1"}`)
	_, err = NewClient(opts(srv.URL)).Payments.Capture(context.Background(), "0xab", SubmitTransactionRequest{SignedTransaction: "0x02"})
	wantNetworkError(t, err)
	if n.Load() != 1 {
		t.Errorf("the capture was sent %d times, want once", n.Load())
	}
}

// 204 has no body by definition, and a call that decodes nothing does not miss one.
func TestLegitimatelyEmptyBodies(t *testing.T) {
	for _, status := range []int{200, 204} {
		srv, _ := cutServer(t, 0, status, "", "")
		if err := NewClient(ClientOptions{BaseURL: srv.URL}).Webhooks.Delete(context.Background(), "w1"); err != nil {
			t.Errorf("HTTP %d: %v", status, err)
		}
	}
}

// A submit that fails names the payout, and still exposes the cause.
func TestPayoutSubmitErrorNamesThePayout(t *testing.T) {
	g := newPayoutGateway(t)
	inner := g.server()
	defer inner.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/submit") {
			w.WriteHeader(502)
			_, _ = io.WriteString(w, `{"code":"rpc_unavailable","detail":"no answer"}`)
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	key, _ := HexToPrivateKey(payoutTestKey)
	_, err := NewClient(ClientOptions{BaseURL: srv.URL}).Payouts.PrepareAndSubmit(context.Background(),
		PreparePayoutRequest{DestinationID: payoutDestID, Amount: "125.50"}, key)
	var se *PayoutSubmitError
	if !errors.As(err, &se) || se.PayoutID != payoutID {
		t.Fatalf("err = %v, want a PayoutSubmitError for %s", err, payoutID)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "rpc_unavailable" {
		t.Errorf("the cause is hidden: %v", err)
	}
}
