package rail0

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// answering serves one fixed answer and counts the requests.
func answering(t *testing.T, status int, body string, opts ClientOptions) (*Client, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	opts.BaseURL = srv.URL
	return NewClient(opts), &n
}

func TestUnexpectedBodiesAreErrors(t *testing.T) {
	ctx := context.Background()
	list := func(c *Client) error { _, err := c.Payments.List(ctx, ListPaymentsParams{Status: "x"}); return err }
	get := func(c *Client) error { _, err := c.Payments.Get(ctx, "p1"); return err }
	capture := func(c *Client) error {
		_, err := c.Payments.Capture(ctx, "p1", SubmitTransactionRequest{})
		return err
	}
	del := func(c *Client) error { return c.Webhooks.Delete(ctx, "w1") }
	for _, tc := range []struct {
		name   string
		status int
		body   string
		call   func(*Client) error
	}{
		{"html", 200, `<html>login secret</html>`, get},
		{"cut json", 200, `{"id":"secret`, get},
		{"list: object", 200, `{"data":[],"x":"secret"}`, list},
		{"list: null", 200, `null`, list},
		{"object: array", 200, `[{"id":"secret"}]`, get},
		{"object: null", 200, `null`, get},
		{"object: string", 200, `"secret"`, get},
		{"object: number", 200, `7`, get},
		{"object without id", 200, `{"status":"secret"}`, get},
		{"object with a null id", 200, `{"id":null}`, get},
		{"wrong field type", 200, `{"id":"p1","chain_id":"secret"}`, get},
		{"write without id", 202, `{"status":"secret"}`, capture},
		{"write: 204", 204, ``, capture},
		{"delete answered with a page", 200, `<html>secret</html>`, del},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged []LogEntry
			c, n := answering(t, tc.status, tc.body, ClientOptions{MaxRetries: 2, RetryOn429: true, RetryDelay: time.Millisecond,
				Logger: func(e LogEntry) { logged = append(logged, e) }})
			err := tc.call(c)
			var ue *UnexpectedResponseError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v (%T), want an UnexpectedResponseError", err, err)
			}
			if ue.Status != tc.status || ue.Method == "" || !strings.HasPrefix(ue.Path, "/") || strings.Contains(ue.Path, "?") {
				t.Errorf("error = %+v", ue)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("the message quotes the body: %v", err)
			}
			if wrote := strings.Contains(err.Error(), "may have been carried out"); wrote != (ue.Method != "GET") {
				t.Errorf("message for a %s: %v", ue.Method, err)
			}
			if n.Load() != 1 {
				t.Errorf("sent %d times, want once", n.Load())
			}
			if len(logged) != 1 || logged[0].Err == nil || logged[0].WillRetry || logged[0].ResponseBody != nil {
				t.Errorf("log = %+v", logged)
			}
		})
	}
}

// Every single record needs its id, whichever type it decodes into.
func TestSingleRecordsNeedTheirID(t *testing.T) {
	ctx := context.Background()
	for name, call := range map[string]func(*Client) error{
		"account":     func(c *Client) error { _, err := c.Accounts.Get(ctx, "a"); return err },
		"wallet":      func(c *Client) error { _, err := c.Wallets.Get(ctx, "a", "w"); return err },
		"webhook":     func(c *Client) error { _, err := c.Webhooks.RotateSecret(ctx, "w"); return err },
		"payout":      func(c *Client) error { _, err := c.Payouts.Get(ctx, "p"); return err },
		"destination": func(c *Client) error { _, err := c.PayoutDestinations.Get(ctx, "d"); return err },
		"transaction": func(c *Client) error { _, err := c.Payments.GetTransaction(ctx, "p", "t"); return err },
		"admin account": func(c *Client) error {
			_, err := c.Admin.Account(ctx, "a")
			return err
		},
		"admin payout":      func(c *Client) error { _, err := c.Admin.Payout(ctx, "p"); return err },
		"admin destination": func(c *Client) error { _, err := c.Admin.PayoutDestination(ctx, "d"); return err },
		"admin webhook":     func(c *Client) error { _, err := c.Admin.ResetWebhookCircuit(ctx, "w"); return err },
		"write mode":        func(c *Client) error { _, err := c.Admin.EnableWriteMode(ctx); return err },
		"nonce":             func(c *Client) error { _, err := c.Auth.GetNonce(ctx); return err },
	} {
		c, _ := answering(t, 200, `{}`, ClientOptions{})
		var ue *UnexpectedResponseError
		if err := call(c); !errors.As(err, &ue) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// What must keep working: phase 1 of a refund has no transaction yet, some answers have
// no id by design, and new fields or enum values are not errors.
func TestExpectedBodiesAreAccepted(t *testing.T) {
	ctx := context.Background()
	c, _ := answering(t, 200, `{"signing_payload":{"primaryType":"ReceiveWithAuthorization"}}`, ClientOptions{})
	if tx, err := c.Payments.RefundPrepare(ctx, "p1", PrepareRequest{Amount: "1"}); err != nil || tx.SigningPayload == nil {
		t.Errorf("refund phase 1: %+v, %v", tx, err)
	}
	c, _ = answering(t, 200, `{}`, ClientOptions{})
	if err := c.Auth.Revoke(ctx, "t"); err != nil {
		t.Errorf("Revoke: %v", err)
	}
	if _, err := c.PayoutDestinations.Reserves(ctx, "d"); err != nil {
		t.Errorf("Reserves: %v", err)
	}
	c, _ = answering(t, 200, ` [{"id":"p1","status":"a_new_status","a_new_field":{"x":1}}]`, ClientOptions{})
	if page, err := c.Payments.List(ctx); err != nil || page.Data[0].Status != "a_new_status" {
		t.Errorf("List: %+v, %v", page, err)
	}
}

func TestLoginWithoutATokenKeepsTheSession(t *testing.T) {
	c, _ := answering(t, 201, `{"address":"0x1"}`, ClientOptions{Token: "jwt"})
	if _, err := c.Auth.Verify(context.Background(), AuthRequest{}); err == nil {
		t.Error("a session without a token read as a login")
	}
	if got := c.http.getToken(); got != "jwt" {
		t.Errorf("token = %q, want the previous one", got)
	}
}

// An answer with no code of its own is still an APIError with its status.
func TestErrorWithoutACode(t *testing.T) {
	for _, body := range []string{"", "<html>", "null", `["x"]`, `{"code":5,"detail":7}`, `{}`} {
		c, _ := answering(t, 502, body, ClientOptions{})
		_, err := c.Payments.Get(context.Background(), "p1")
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 502 || apiErr.Code != CodeUnknownError || string(apiErr.Body) != body {
			t.Errorf("%q: err = %v", body, err)
		}
	}
	c, _ := answering(t, 409, `{"code":"payout_in_progress","detail":"x","payout_id":"po-1"}`, ClientOptions{})
	_, err := c.Payouts.Prepare(context.Background(), PreparePayoutRequest{})
	var apiErr *APIError
	var extra struct {
		PayoutID string `json:"payout_id"`
	}
	if !errors.As(err, &apiErr) || json.Unmarshal(apiErr.Body, &extra) != nil || extra.PayoutID != "po-1" {
		t.Errorf("payout_id is not reachable: %v", err)
	}
}

func TestAbsurdRetryAfterIsIgnored(t *testing.T) {
	for v, want := range map[string]time.Duration{
		"30": 30 * time.Second, "86400": 24 * time.Hour, "86401": 0, "99999999999": 0,
		"9223372036854775807": 0, "99999999999999999999999": 0, "Infinity": 0, "NaN": 0, "-5": 0,
		"Fri, 31 Dec 9999 23:59:59 GMT": 0,
	} {
		if got := parseRetryAfter(http.Header{"Retry-After": {v}}); got != want {
			t.Errorf("Retry-After %q = %s, want %s", v, got, want)
		}
	}
}

// After a signature exists, an answer that cannot be read is a failed SUBMIT: the error
// names the payout to look at.
func TestUnreadableSubmitAnswerNamesThePayout(t *testing.T) {
	g := newPayoutGateway(t)
	inner := g.server()
	defer inner.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/submit") {
			_, _ = w.Write([]byte(`{"status":"submitted"}`))
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	key, _ := HexToPrivateKey(payoutTestKey)
	_, err := NewClient(ClientOptions{BaseURL: srv.URL}).Payouts.PrepareAndSubmit(context.Background(),
		PreparePayoutRequest{DestinationID: payoutDestID, Amount: "125.50"}, key)
	var submitErr *PayoutSubmitError
	var ue *UnexpectedResponseError
	if !errors.As(err, &submitErr) || submitErr.PayoutID != payoutID || !errors.As(err, &ue) {
		t.Errorf("err = %v", err)
	}
}
