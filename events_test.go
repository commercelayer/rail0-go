package rail0

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEventsListQueryAndCursor(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("X-Next-Cursor", "evt_2")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"evt_1","topic":"payments.captured","emitted_at":"2026-12-21T00:00:00Z"},{"id":"evt_2","topic":"payouts.failed","emitted_at":"2026-12-21T00:00:01Z"}]`))
	}))
	defer srv.Close()
	c := NewClient(ClientOptions{BaseURL: srv.URL})
	page, err := c.Events.List(context.Background(), ListEventsParams{
		After: "evt_0", Since: "2026-12-20T00:00:00Z", Topics: []string{"payments.captured", "payouts.failed"}, PerPage: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/events" {
		t.Errorf("path = %s", gotPath)
	}
	want := "after=evt_0&per_page=2&since=2026-12-20T00%3A00%3A00Z&topic=payments.captured%2Cpayouts.failed"
	if gotQuery != want {
		t.Errorf("query = %s, want %s", gotQuery, want)
	}
	if len(page.Data) != 2 || page.Data[0].ID != "evt_1" || page.Data[1].Topic != "payouts.failed" {
		t.Errorf("data = %+v", page.Data)
	}
	if page.Meta.NextCursor != "evt_2" {
		t.Errorf("next cursor = %q", page.Meta.NextCursor)
	}
}

func TestEmailNotificationSettingJSON(t *testing.T) {
	for name, tc := range map[string]struct {
		req  UpdateAccountRequest
		want string
	}{
		"untouched": {UpdateAccountRequest{Name: "x"}, `{"name":"x"}`},
		"topics":    {UpdateAccountRequest{EmailNotifications: EmailTopics("payments.disputed", "payouts.failed")}, `{"email_notifications":["payments.disputed","payouts.failed"]}`},
		"no mail":   {UpdateAccountRequest{EmailNotifications: EmailTopics()}, `{"email_notifications":[]}`},
		"default":   {UpdateAccountRequest{EmailNotifications: EmailNotificationsDefault()}, `{"email_notifications":null}`},
	} {
		b, err := json.Marshal(tc.req)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tc.want {
			t.Errorf("%s: %s, want %s", name, b, tc.want)
		}
	}
}

func TestAccountReadsEmailNotifications(t *testing.T) {
	var a Account
	if err := json.Unmarshal([]byte(`{"id":"a","email_notifications":[],"email_notification_options":{"custom":true,"default":["payments.disputed"],"available":["payments.disputed","payouts.failed"]}}`), &a); err != nil {
		t.Fatal(err)
	}
	if a.EmailNotificationOptions == nil || !a.EmailNotificationOptions.Custom || len(a.EmailNotificationOptions.Available) != 2 || len(a.EmailNotifications) != 0 {
		t.Errorf("account = %+v", a)
	}
}

func TestRefundPrepareSendsReasonAndNote(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"t","operation":"refund","refund_reason":"returned","refund_reason_description":"Goods returned","refund_note":"sorry"}`))
	}))
	defer srv.Close()
	c := NewClient(ClientOptions{BaseURL: srv.URL})
	id := Bytes32("0x" + "11111111111111111111111111111111111111111111111111111111111111aa"[:64])
	tx, err := c.Payments.RefundPrepare(context.Background(), id, PrepareRequest{Amount: "1", Signature: "0xsig", Reason: RefundReasonReturned, Note: "sorry"})
	if err != nil {
		t.Fatal(err)
	}
	if body["reason"] != "returned" || body["note"] != "sorry" {
		t.Errorf("body = %v", body)
	}
	if tx.RefundReason != "returned" || tx.RefundReasonDescription != "Goods returned" || tx.RefundNote != "sorry" {
		t.Errorf("tx = %+v", tx)
	}
	// Phase 1 without them sends neither key.
	body = nil
	_, _ = c.Payments.RefundPrepare(context.Background(), id, PrepareRequest{Amount: "1"})
	if _, ok := body["reason"]; ok {
		t.Errorf("reason sent when unset: %v", body)
	}
}
