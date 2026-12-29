package rail0

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
)

// UnexpectedResponseError is returned when the gateway (or something in front of it)
// answered 2xx with a body that is not what the call expects: not JSON, an array where an
// object belongs or the reverse, or a record without its id. Such an answer used to read
// as a success over empty values.
//
// It is never retried. For a write it does NOT mean that nothing happened: read the
// resource back before repeating the operation. The message never quotes the body, which
// may hold a token or a secret.
type UnexpectedResponseError struct {
	// Status is the HTTP status code, always a 2xx.
	Status int
	// Method and Path are the request's (the path without its query string).
	Method string
	Path   string
	// Err is the JSON decoding error behind it, nil when the body decoded but was not
	// what the call expects.
	Err error

	reason string
}

func (e *UnexpectedResponseError) Error() string {
	msg := fmt.Sprintf("rail0: unexpected response to %s %s (HTTP %d): %s", e.Method, e.Path, e.Status, e.reason)
	if e.Method != http.MethodGet {
		msg += " — the operation may have been carried out: read the resource back before repeating it"
	}
	return msg
}

func (e *UnexpectedResponseError) Unwrap() error { return e.Err }

// decodeBody decodes a whole 2xx body into out and checks it is what the call expects:
// an array for a slice, an object for a struct or a map, with the key field of the record
// (missingKey). nil out is a call that expects no body: an empty one, or an object it
// ignores. The caller fills in Status, Method and Path.
func decodeBody(raw []byte, out any) *UnexpectedResponseError {
	if out == nil && len(raw) == 0 {
		return nil
	}
	if len(raw) == 0 { // a 204: any other empty body is a lost one (lostBodyError)
		return &UnexpectedResponseError{reason: "it has no body"}
	}
	if !json.Valid(raw) {
		var v any
		return &UnexpectedResponseError{reason: "the body is not valid JSON", Err: json.Unmarshal(raw, &v)}
	}

	want, name := byte('{'), "an object"
	if out != nil && reflect.TypeOf(out).Elem().Kind() == reflect.Slice {
		want, name = '[', "an array"
	}
	if bytes.TrimLeft(raw, " \t\r\n")[0] != want {
		return &UnexpectedResponseError{reason: "the body is not " + name}
	}
	if out == nil {
		return nil
	}

	if err := json.Unmarshal(raw, out); err != nil {
		// Only the field's name: the decoder's own message can quote the value.
		reason := "the body does not have the expected types"
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			reason = fmt.Sprintf("the field %q does not have the expected type", te.Field)
		}
		return &UnexpectedResponseError{reason: reason, Err: err}
	}
	if key := missingKey(out); key != "" {
		return &UnexpectedResponseError{reason: fmt.Sprintf("the body has no %q", key)}
	}
	return nil
}

// missingKey names the field a decoded single record cannot do without, when it is
// absent or blank; "" when the record has it, or is of a type the gateway does not
// identify on every route (analytics, balances, reserves, health, …).
//
// Checked on the decoded value rather than with an UnmarshalJSON on the types: the
// operator's types embed the public ones and would inherit it, losing their own fields.
func missingKey(out any) string {
	id := ""
	switch v := out.(type) {
	case *AuthResponse:
		if v.Token == "" {
			return "token"
		}
		return ""
	case *WriteModeToken:
		if v.Token == "" {
			return "token"
		}
		return ""
	case *NonceResponse:
		if v.Nonce == "" {
			return "nonce"
		}
		return ""
	case *Transaction:
		// Phase 1 of a refund prepare opens no transaction: it answers the payload to
		// sign and nothing else.
		if v.SigningPayload != nil {
			return ""
		}
		id = v.ID
	case *polledPayment:
		if v.ID != "" && v.InFlight == nil {
			return "in_flight"
		}
		id = v.ID
	case *Payment:
		id = v.ID
	case *Payout:
		id = v.ID
	case *PayoutDestination:
		id = v.ID
	case *Wallet:
		id = v.ID
	case *Account:
		id = v.ID
	case *Webhook:
		id = v.ID
	case *AccountFull:
		id = v.ID
	case *OperatorPayout:
		id = v.ID
	case *OperatorPayoutDestination:
		id = v.ID
	case *OperatorWebhook:
		id = v.ID
	default:
		return ""
	}
	if id == "" {
		return "id"
	}
	return ""
}
