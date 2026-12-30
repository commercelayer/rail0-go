package rail0

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// WebhooksService exposes webhook subscription management (requires JWT).
type WebhooksService struct {
	http *httpClient
}

// Webhook topics. A webhook subscribes to a non-empty SET of them (Topics on
// CreateWebhookRequest / UpdateWebhookRequest), and two webhooks for the same
// callback URL may not share one — see CreateWebhookRequest.
const (
	TopicPaymentsCreated    = "payments.created"
	TopicPaymentsSigned     = "payments.signed"
	TopicPaymentsAuthorized = "payments.authorized"
	TopicPaymentsCharged    = "payments.charged"
	TopicPaymentsCaptured   = "payments.captured"
	TopicPaymentsVoided     = "payments.voided"
	TopicPaymentsReleased   = "payments.released"
	TopicPaymentsRefunded   = "payments.refunded"
	// The escrow came back because a never-captured authorization's window lapsed — no
	// attempt involved, which is why it is its own topic and not a flavour of failed.
	TopicPaymentsExpired       = "payments.expired"
	TopicPaymentsFailed        = "payments.failed"
	TopicPaymentsDisputed      = "payments.disputed"
	TopicPaymentsDisputeClosed = "payments.dispute_closed"
	// A WARNING, not a transition: an authorization with escrow still capturable
	// (authorized, partially_captured or partially_refunded, capturable_amount > 0)
	// is about to lapse — its authorization_expiry falls inside the gateway's notice
	// window (AUTHORIZATION_EXPIRING_NOTICE, 24h by default). Sent at most once per
	// payment, while there is still time to capture; the payment's status does not
	// change, and the payload's `transaction` is null. Seconds left is the payload's
	// payment.authorization_expiry minus its emitted_at (gateway #366) — not a field
	// of its own, since it would be stale on every retry.
	// A window that already closed gets TopicPaymentsExpired instead, never this.
	TopicPaymentsAuthorizationExpiring = "payments.authorization_expiring"

	// Payout topics carry the same envelope (id, emitted_at, topic) with the subject
	// under its own key instead of payment/transaction: `payout` (the Payout, as
	// Payouts.Get returns it) or `payout_destination` (the PayoutDestination).
	//
	// TopicPayoutsConfirmed: a payout's transfer was mined and carries the expected
	// ERC-20 Transfer. Can follow a TopicPayoutsFailed for the same payout when a late
	// hash revived one that failed submission_timeout or dropped.
	TopicPayoutsConfirmed = "payouts.confirmed"
	// TopicPayoutsFailed: ONE topic for every way a payout fails — its error_code says
	// which (reverted, foreign_transfer, dropped, submission_timeout, cancelled).
	TopicPayoutsFailed = "payouts.failed"
	// TopicPayoutDestinationsVerified: PayoutDestinations.Confirm verified a destination.
	TopicPayoutDestinationsVerified = "payout_destinations.verified"
)

// Webhook (the webhook subscription shape, including the SharedSecret returned
// only on create and rotate_secret) and EventCallback (a single delivery
// attempt) are generated from the gateway OpenAPI schema in types_gen.go.

// Headers carried by every webhook delivery. HeaderWebhookSignaturePrevious is
// present only inside the grace window after RotateSecret: the same digest under
// the REPLACED secret, so an endpoint still holding the old key verifies that one
// instead (see RotateSecret).
const (
	HeaderWebhookTopic             = "X-Rail0-Topic"
	HeaderWebhookTimestamp         = "X-Rail0-Timestamp"
	HeaderWebhookSignature         = "X-Rail0-Signature"
	HeaderWebhookSignaturePrevious = "X-Rail0-Signature-Previous"
)

// WebhookToleranceSecs is the accepted clock skew, in seconds, between the
// delivery's X-Rail0-Timestamp and now — applied symmetrically (a timestamp too
// far in the FUTURE is rejected too, since a clock an attacker controls is not
// evidence of freshness). Matches the gateway's own ±5 minutes.
const WebhookToleranceSecs = 300

// VerifyWebhookSignature reports whether a webhook delivery is authentic: an
// HMAC-SHA256 over "{timestamp}.{body}" keyed with the webhook's shared secret,
// compared in constant time, plus a timestamp inside WebhookToleranceSecs.
//
// secret is the one-time SharedSecret from Create/RotateSecret; body is the RAW
// request body (verify before any JSON re-parse — re-serialising changes the bytes
// and invalidates the digest); timestamp and signature are the X-Rail0-Timestamp
// and X-Rail0-Signature header values verbatim.
//
//	body, _ := io.ReadAll(r.Body)
//	if !rail0.VerifyWebhookSignature(secret, string(body),
//	    r.Header.Get(rail0.HeaderWebhookTimestamp), r.Header.Get(rail0.HeaderWebhookSignature)) {
//	    http.Error(w, "invalid signature", http.StatusUnauthorized)
//	    return
//	}
//
// The timestamp is what bounds a replay: it is inside the signed preimage, so it
// cannot be edited, and refusing a stale one is what stops a captured delivery
// from being replayed forever. This requires a gateway that sends the timestamped
// signature (rail0-gateway#176, from 2026-07-31); against an older gateway, which
// signed the body alone with no X-Rail0-Timestamp, every delivery fails here.
func VerifyWebhookSignature(secret, body, timestamp, signature string) bool {
	// A blank secret would make the digest trivially forgeable (anyone can compute
	// HMAC("", …)), so treat it as a failure rather than fail open.
	if secret == "" || timestamp == "" || signature == "" {
		return false
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(timestamp), 10, 64)
	if err != nil {
		return false
	}
	if drift := time.Now().Unix() - ts; drift > WebhookToleranceSecs || drift < -WebhookToleranceSecs {
		return false
	}
	// Decoding the candidate (rather than hex-encoding ours) keeps the comparison on
	// raw bytes: hmac.Equal is constant time, and hex case never matters.
	got, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	// The timestamp is signed exactly as it arrived on the wire — the gateway keys
	// the digest with that same string, so a normalized copy would not match.
	mac.Write([]byte(timestamp + "." + body))
	return hmac.Equal(mac.Sum(nil), got)
}

// VerifyWebhookRequest is VerifyWebhookSignature over a request's headers, during a secret
// rotation too: a delivery passes when secret made X-Rail0-Signature or, inside the grace
// window after RotateSecret, X-Rail0-Signature-Previous. The handler needs no change to
// rotate, and the new secret can be deployed at any time in the window.
//
//	body, _ := io.ReadAll(r.Body) // the RAW body, before any JSON parsing
//	if !rail0.VerifyWebhookRequest(secret, body, r.Header) {
//	    http.Error(w, "invalid signature", http.StatusUnauthorized)
//	    return
//	}
func VerifyWebhookRequest(secret string, body []byte, header http.Header) bool {
	timestamp := header.Get(HeaderWebhookTimestamp)
	for _, name := range []string{HeaderWebhookSignature, HeaderWebhookSignaturePrevious} {
		if VerifyWebhookSignature(secret, string(body), timestamp, header.Get(name)) {
			return true
		}
	}
	return false
}

// ListWebhooksParams holds optional query parameters for WebhooksService.List.
type ListWebhooksParams struct {
	Topic        string // filter to subscriptions that include this topic
	Active       *bool  // filter by active flag; nil = no filter
	CircuitState string // filter by circuit state ("closed" or "open")
	Sort         string // sort fields: comma-separated, prefix with - for desc
	Page         int    // page number (1-based); 0 = use server default
	PerPage      int    // items per page; 0 = use server default
}

// List returns the account's webhooks (requires JWT).
func (s *WebhooksService) List(ctx context.Context, params ...ListWebhooksParams) (*PaginatedResponse[Webhook], error) {
	path := "/webhooks"
	if len(params) > 0 {
		p := params[0]
		q := url.Values{}
		if p.Topic != "" {
			q.Set("topic", p.Topic)
		}
		if p.Active != nil {
			q.Set("active", strconv.FormatBool(*p.Active))
		}
		if p.CircuitState != "" {
			q.Set("circuit_state", p.CircuitState)
		}
		if p.Sort != "" {
			q.Set("sort", p.Sort)
		}
		if p.Page > 0 {
			q.Set("page", strconv.Itoa(p.Page))
		}
		if p.PerPage > 0 {
			q.Set("per_page", strconv.Itoa(p.PerPage))
		}
		if len(q) > 0 {
			path = path + "?" + q.Encode()
		}
	}
	// Bare JSON array + pagination headers (not a {data,meta} envelope).
	var data []Webhook
	hdr, err := s.http.getList(ctx, path, &data)
	if err != nil {
		return nil, err
	}
	return &PaginatedResponse[Webhook]{Data: data, Meta: pageMetaFromHeaders(hdr)}, nil
}

// CreateWebhookRequest is the body for WebhooksService.Create.
//
// One subscription covers a SET of topics, and that is the point: four events on one
// endpoint used to mean four subscriptions, so four shared secrets to verify against and
// four rotations to coordinate. Now it is one secret and one circuit breaker.
//
// Two subscriptions for the same CallbackURL must not overlap — one holding
// TopicPaymentsAuthorized and another holding it alongside two more would deliver every
// authorization twice, signed with two different keys — so the gateway answers 409 and
// names the topic that collided.
type CreateWebhookRequest struct {
	Name        string   `json:"name"`
	CallbackURL string   `json:"callback_url"`
	Topics      []string `json:"topics"`
}

// Create registers a new webhook (requires JWT). The response includes the
// one-time SharedSecret used to verify delivery signatures.
func (s *WebhooksService) Create(ctx context.Context, req CreateWebhookRequest) (*Webhook, error) {
	var out Webhook
	if err := s.http.post(ctx, "/webhooks", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Get fetches a single webhook (requires JWT).
func (s *WebhooksService) Get(ctx context.Context, id string) (*Webhook, error) {
	var out Webhook
	if err := s.http.get(ctx, pathf("/webhooks/%s", id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateWebhookRequest holds the fields that can be patched on a webhook.
//
// Topics REPLACES the whole set rather than adding to it — which is the only version that
// can also remove one — so send the union to add and the remainder to drop. The shared
// secret is untouched: changing what an endpoint receives is not a reason to re-key it.
type UpdateWebhookRequest struct {
	Name        string   `json:"name,omitempty"`
	CallbackURL string   `json:"callback_url,omitempty"`
	Topics      []string `json:"topics,omitempty"`
}

// Update patches a webhook (requires JWT).
func (s *WebhooksService) Update(ctx context.Context, id string, req UpdateWebhookRequest) (*Webhook, error) {
	var out Webhook
	if err := s.http.patch(ctx, pathf("/webhooks/%s", id), req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Enable re-enables a disabled webhook (requires JWT).
func (s *WebhooksService) Enable(ctx context.Context, id string) (*Webhook, error) {
	return s.putAction(ctx, id, "enable")
}

// Disable disables a webhook (requires JWT).
func (s *WebhooksService) Disable(ctx context.Context, id string) (*Webhook, error) {
	return s.putAction(ctx, id, "disable")
}

// RotateSecret generates a new shared secret and returns it once on the response
// (requires JWT).
//
// The replaced secret is kept for a grace window (the gateway's
// WEBHOOK_SECRET_GRACE, one hour by default): inside it every delivery carries
// X-Rail0-Signature under the new key AND X-Rail0-Signature-Previous under the
// old one, so an endpoint verifies with whichever key it has deployed and no
// delivery in flight at rotation becomes unverifiable: VerifyWebhookRequest
// accepts either. The old key signs only, is never honoured past the window, and a second rotation
// inside it drops the oldest key.
func (s *WebhooksService) RotateSecret(ctx context.Context, id string) (*Webhook, error) {
	return s.putAction(ctx, id, "rotate_secret")
}

// ResetCircuit resets the delivery circuit breaker and re-enables the webhook
// (requires JWT).
func (s *WebhooksService) ResetCircuit(ctx context.Context, id string) (*Webhook, error) {
	return s.putAction(ctx, id, "reset_circuit")
}

// Test sends a test event to the webhook's callback now and reports what the
// endpoint did (POST /webhooks/{id}/test, requires JWT). The event has topic
// "webhooks.test", "test": true and no payment, and is signed and delivered like a
// real one. Synchronous, one attempt, not logged in the delivery log and not counted
// by the circuit breaker; it works on a disabled webhook. A refusal by the endpoint
// is a result, not an error: read Delivered.
func (s *WebhooksService) Test(ctx context.Context, id string) (*WebhookTestResult, error) {
	var out WebhookTestResult
	if err := s.http.post(ctx, pathf("/webhooks/%s/test", id), struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// putAction issues PUT /webhooks/{id}/{action} for the no-body state-transition
// endpoints (enable, disable, rotate_secret, reset_circuit).
func (s *WebhooksService) putAction(ctx context.Context, id, action string) (*Webhook, error) {
	var out Webhook
	if err := s.http.put(ctx, pathf("/webhooks/%s/%s", id, action), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListEventCallbacksParams holds optional query parameters for EventCallbacks.
type ListEventCallbacksParams struct {
	Status       string // filter by delivery status ("delivered" or "failed" — no row is ever pending)
	Topic        string // filter by event topic
	PaymentID    string // filter by the payment the delivery is for (its UUID or 0x rail0_id)
	ResponseCode string // filter by the subscriber's exact HTTP response code (e.g. "500")
	Since        string // only deliveries at/after this ISO-8601 time
	Until        string // only deliveries at/before this ISO-8601 time
	Sort         string // sort fields: comma-separated, prefix with - for desc
	Page         int    // page number (1-based); 0 = use server default
	PerPage      int    // items per page; 0 = use server default
}

// EventCallbacks lists delivery attempts for a webhook (requires JWT).
func (s *WebhooksService) EventCallbacks(ctx context.Context, id string, params ...ListEventCallbacksParams) (*PaginatedResponse[EventCallback], error) {
	path := pathf("/webhooks/%s/event_callbacks", id)
	if len(params) > 0 {
		p := params[0]
		q := url.Values{}
		if p.Status != "" {
			q.Set("status", p.Status)
		}
		if p.Topic != "" {
			q.Set("topic", p.Topic)
		}
		if p.PaymentID != "" {
			q.Set("payment_id", p.PaymentID)
		}
		if p.ResponseCode != "" {
			q.Set("response_code", p.ResponseCode)
		}
		if p.Since != "" {
			q.Set("since", p.Since)
		}
		if p.Until != "" {
			q.Set("until", p.Until)
		}
		if p.Sort != "" {
			q.Set("sort", p.Sort)
		}
		if p.Page > 0 {
			q.Set("page", strconv.Itoa(p.Page))
		}
		if p.PerPage > 0 {
			q.Set("per_page", strconv.Itoa(p.PerPage))
		}
		if len(q) > 0 {
			path = path + "?" + q.Encode()
		}
	}
	// Bare JSON array + pagination headers (not a {data,meta} envelope).
	var data []EventCallback
	hdr, err := s.http.getList(ctx, path, &data)
	if err != nil {
		return nil, err
	}
	return &PaginatedResponse[EventCallback]{Data: data, Meta: pageMetaFromHeaders(hdr)}, nil
}

// RedeliverResult is the gateway's acknowledgement of a queued redelivery.
// Status is "queued": the replay is accepted for asynchronous delivery, not yet
// delivered.
type RedeliverResult struct {
	Status string `json:"status"`
}

// Redeliver replays one recorded delivery attempt's exact payload
// (POST /webhooks/{id}/event_callbacks/{callback_id}/redeliver, requires JWT).
//
// This is the recovery path for events lost while the webhook was failing:
// every event callback stores the payload it sent, and a replay sends THAT
// payload verbatim — the same embedded event id, so a consumer that already
// processed it can deduplicate — under a fresh timestamped signature.
//
// The gateway answers 202 once the replay is queued; delivery itself is
// asynchronous and goes through the normal dispatcher, with the same SSRF
// checks, retries and circuit-breaker accounting as a first delivery. In
// particular a disabled webhook (including one whose circuit opened) drops the
// replay silently, so call Enable or ResetCircuit first. The gateway answers
// 404 for a webhook or callback that is not the caller's, a malformed callback
// id, or a callback recorded before payloads were stored (nothing to replay).
// Watch EventCallbacks for the new attempt to see the outcome.
func (s *WebhooksService) Redeliver(ctx context.Context, webhookID, callbackID string) (*RedeliverResult, error) {
	var out RedeliverResult
	path := pathf("/webhooks/%s/event_callbacks/%s/redeliver", webhookID, callbackID)
	if err := s.http.post(ctx, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Delete removes a webhook (requires JWT). Returns 204 No Content.
func (s *WebhooksService) Delete(ctx context.Context, id string) error {
	return s.http.delete(ctx, pathf("/webhooks/%s", id), nil)
}
