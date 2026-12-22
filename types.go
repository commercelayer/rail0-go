package rail0

// Payment (the full payment record, merged from the OpenAPI Payment and
// PaymentDetail schemas), Transaction, Wallet, and Error are generated from the
// gateway OpenAPI schema in types_gen.go.

// CreatePaymentRequest is the flat body for POST /payments.
type CreatePaymentRequest struct {
	ChainID int    `json:"chain_id"`
	Mode    string `json:"mode"`
	// Human decimal amount (e.g. "10.50") — the gateway converts to token base units.
	Amount      string  `json:"amount"`
	Token       Address `json:"token"`
	Payer       Address `json:"payer"`
	Payee       Address `json:"payee"`
	Description string  `json:"description,omitempty"`
	Metadata    *any    `json:"metadata,omitempty"`
	// Reference is this payment's identifier in the merchant's own system (e.g. an
	// order, invoice or cart id there), at most 128 characters; not unique, and an
	// idempotency term. ReferenceOrigin names that system: a lowercase slug
	// (a-z, 0-9, . _ -), e.g. "commercelayer"; it needs a Reference.
	Reference       string `json:"reference,omitempty"`
	ReferenceOrigin string `json:"reference_origin,omitempty"`
}

// UpdatePaymentRequest is the body for PATCH /payments/{id}. Every field is a
// pointer: nil leaves it untouched (not sent), a pointer to "" clears it, any other
// value replaces it. At least one must be set (400 otherwise). Off-chain only.
//
//   - Description: either party, max 255 characters.
//   - MerchantNote: the PAYEE's internal note, max 2000 characters — never shown to
//     the payer, not in webhooks.
//   - Reference / ReferenceOrigin: the payment's identifier in the merchant's own
//     system and which system; the payee corrects them. Clearing the reference clears
//     its origin.
//
// The last three are the payee's: the payer gets 403 not_the_payee.
//
// Before this release Description had no omitempty and a nil one cleared it;
// now nil means "leave it", so pass a pointer to "" to clear.
type UpdatePaymentRequest struct {
	Description     *string `json:"description,omitempty"`
	MerchantNote    *string `json:"merchant_note,omitempty"`
	Reference       *string `json:"reference,omitempty"`
	ReferenceOrigin *string `json:"reference_origin,omitempty"`
}

// PayerSignatureRequest is the body for PUT /payments/{id}/sign.
type PayerSignatureRequest struct {
	// 65-byte secp256k1 signature (0x-prefixed, 132 chars): r (32) + s (32) + v (1).
	Signature string `json:"signature"`
}

// PrepareRequest is the optional body for POST /payments/{id}/{op}/prepare.
//   - Amount is required for capture and refund — a human decimal (e.g. "10.50");
//     the gateway converts to token base units.
//   - Signature is the payee's EIP-3009 signature, required for refund phase-2.
//   - From is the release submitter — the payer or the payee; empty means the
//     signed-in caller.
//
// Omit Signature on the refund prepare call to receive the EIP-3009 signing
// payload (refund phase-1) instead of an unsigned transaction.
type PrepareRequest struct {
	Amount    string  `json:"amount,omitempty"`
	Signature string  `json:"signature,omitempty"`
	From      Address `json:"from,omitempty"`
	// Reason is refund only, optional: why the refund is made, a RefundReason
	// (anything else is 422 unknown_refund_reason). Off-chain and not signed;
	// validated on both phases but stored by phase 2, so send it there.
	Reason RefundReason `json:"reason,omitempty"`
	// Note is refund only, optional: a short message to the payer, at most 255
	// characters (422 invalid_refund_note beyond). Stored by phase 2.
	Note string `json:"note,omitempty"`
}

// RefundReason is why a payee refunds a payment: PrepareRequest.Reason on phase 2
// of RefundPrepare, read back as the refund Transaction's RefundReason. Off-chain,
// so a plain code (not a bytes32 like a dispute's reason). Codes are additive:
// show an unknown one as it is.
type RefundReason string

// The refund reasons the gateway accepts.
const (
	RefundReasonRequestedByCustomer RefundReason = "requested_by_customer"
	RefundReasonOrderCancelled      RefundReason = "order_cancelled"
	RefundReasonReturned            RefundReason = "returned"
	RefundReasonOutOfStock          RefundReason = "out_of_stock"
	RefundReasonDuplicate           RefundReason = "duplicate"
	RefundReasonFraudulent          RefundReason = "fraudulent"
	RefundReasonOther               RefundReason = "other"
)

// SubmitTransactionRequest is the body for POST /payments/{id}/{op}.
type SubmitTransactionRequest struct {
	// RLP-encoded signed EIP-1559 transaction (0x-prefixed).
	SignedTransaction string `json:"signed_transaction"`
}

// SubmitByHashRequest reports a transaction the caller broadcast themselves
// (MetaMask/wallet flow) to POST /payments/{id}/{op}/submitted.
type SubmitByHashRequest struct {
	TransactionHash string `json:"transaction_hash"`
}

// DisputeDetail is a Dispute with its parent payment embedded (the gateway's
// DisputeDetail schema), returned by the account-level DisputesService.List.
// The embedded Dispute promotes its fields, so a DisputeDetail marshals/unmarshals
// exactly like a Dispute plus the extra `payment` object.
type DisputeDetail struct {
	Dispute
	Payment *Payment `json:"payment,omitempty"`
}

// APIErrorBody is the JSON shape of error responses from the RAIL0 API.
// Used internally by the HTTP client to parse non-2xx responses.
//
// The gateway sends a code/title/detail triple: `code` is the specific condition,
// `title` a short label, `detail` a sentence fit to show a user.
//
// Exactly those three, plus whatever context field a route attaches: the gateway trimmed
// the shape and DELETED the older aliases rather than dual-sending them (`status`, the
// wider family; `message`, equal to detail; `error`, Grape's validation text) — see
// rail0-gateway#252. Parsing them was how an older gateway still yielded a useful code;
// there is no older gateway to serve now, and a field that cannot arrive is a fallback
// that cannot fire.
//
// `reason` stays because it is not an alias: it is a genuine sub-cause one route still
// attaches (`signing_payload_unavailable` names the RPC failure behind a 502).
type APIErrorBody struct {
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Reason string `json:"reason"`
}
