package rail0

import (
	"context"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// pagedServer serves three pages of two rows, by cursor only where the gateway would:
// /events always, the other lists when `after` is present. script overrides an answer.
func pagedServer(t *testing.T, script func(w http.ResponseWriter, q url.Values) bool) (*Client, *[]string) {
	t.Helper()
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.String())
		q := r.URL.Query()
		if script != nil && script(w, q) {
			return
		}
		if !q.Has("after") && r.URL.Path != "/events" {
			w.Header().Set("Link", `</payments?page=2>; rel="next"`)
			_, _ = w.Write([]byte(`[{"id":"1"},{"id":"2"}]`))
			return
		}
		n := map[string]int{"": 1, "c1": 3, "c2": 5}[q.Get("after")]
		if n < 5 {
			w.Header().Set("X-Next-Cursor", fmt.Sprintf("c%d", (n+1)/2))
		}
		_, _ = fmt.Fprintf(w, `[{"id":"%d"},{"id":"%d"}]`, n, n+1)
	}))
	t.Cleanup(srv.Close)
	return NewClient(ClientOptions{BaseURL: srv.URL}), &requests
}

func collect[T any](seq iter.Seq2[T, error], id func(T) string) (ids []string, err error) {
	for row, e := range seq {
		if e != nil {
			err = e
			continue
		}
		ids = append(ids, id(row))
	}
	return ids, err
}

func TestAllReadsEveryRow(t *testing.T) {
	c, requests := pagedServer(t, nil)
	ctx := context.Background()
	paymentID := func(p Payment) string { return p.ID }
	want := []string{"1", "2", "3", "4", "5", "6"}

	payments := c.Payments.All(ctx, ListPaymentsParams{Status: "captured", PerPage: 2})
	for range 2 { // ranging again starts the walk again
		if ids, err := collect(payments, paymentID); err != nil || !slices.Equal(ids, want) {
			t.Errorf("payments = %v, %v", ids, err)
		}
	}
	if got := (*requests)[1]; got != "/payments?after=c1&per_page=2&status=captured" {
		t.Errorf("second request = %s, want the filters beside the cursor", got)
	}
	if ids, err := collect(c.Payouts.All(ctx), func(p Payout) string { return p.ID }); err != nil || !slices.Equal(ids, want) {
		t.Errorf("payouts = %v, %v", ids, err)
	}
	if ids, err := collect(c.Events.All(ctx), func(e Event) string { return e.ID }); err != nil || !slices.Equal(ids, want) {
		t.Errorf("events = %v, %v", ids, err)
	}
	if ids, err := collect(c.Events.All(ctx, ListEventsParams{After: "c1"}), func(e Event) string { return e.ID }); err != nil || !slices.Equal(ids, want[2:]) {
		t.Errorf("events after c1 = %v, %v", ids, err)
	}
}

func TestAllReadsPagesOnlyAsConsumed(t *testing.T) {
	c, requests := pagedServer(t, nil)
	for range c.Payments.All(context.Background()) {
		break
	}
	if len(*requests) != 1 {
		t.Errorf("requests = %v, want one", *requests)
	}
}

// A walk that cannot be completed says so: it neither stops quietly nor loops.
func TestAllReportsAnIncompleteWalk(t *testing.T) {
	ctx := context.Background()
	paymentID := func(p Payment) string { return p.ID }
	for _, tc := range []struct {
		name   string
		script func(w http.ResponseWriter, q url.Values) bool
		rows   int
		want   string
	}{
		{"the same cursor again", func(w http.ResponseWriter, _ url.Values) bool {
			w.Header().Set("X-Next-Cursor", "c1")
			_, _ = w.Write([]byte(`[{"id":"1"}]`))
			return true
		}, 2, "twice"},
		{"no cursor paging", func(w http.ResponseWriter, _ url.Values) bool {
			w.Header().Set("Link", `</payments?page=2>; rel="next"`)
			_, _ = w.Write([]byte(`[{"id":"1"}]`))
			return true
		}, 1, "no cursor"},
		{"an error on the second page", func(w http.ResponseWriter, q url.Values) bool {
			if q.Get("after") == "" {
				return false
			}
			w.WriteHeader(503)
			return true
		}, 2, "HTTP 503"},
	} {
		c, _ := pagedServer(t, tc.script)
		ids, err := collect(c.Payments.All(ctx), paymentID)
		if err == nil || !strings.Contains(err.Error(), tc.want) || len(ids) != tc.rows {
			t.Errorf("%s: rows = %v, err = %v", tc.name, ids, err)
		}
	}

	c, requests := pagedServer(t, nil)
	if _, err := collect(c.Payments.All(ctx, ListPaymentsParams{Page: 2}), paymentID); err == nil {
		t.Error("Payments.All took a Page")
	}
	if _, err := collect(c.Payouts.All(ctx, ListPayoutsParams{Page: 2}), func(p Payout) string { return p.ID }); err == nil {
		t.Error("Payouts.All took a Page")
	}
	if len(*requests) != 0 {
		t.Errorf("requests = %v, want none", *requests)
	}
}
