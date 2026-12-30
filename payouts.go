package rail0

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ================================================================
//  Payouts (merchant cash-out, level 1)
// ================================================================
//
// A payout moves a merchant wallet's tokens to a deposit address at a venue of the
// merchant's own (an exchange account, Circle Mint, another wallet they control). The
// gateway does the on-chain leg and nothing else: it builds an unsigned ERC-20
// transfer(address,uint256) from the wallet to a registered destination, and the
// merchant signs it. It never holds funds or keys, and never talks to the venue.
//
// The flow:
//
//  1. Register a destination (PayoutDestinations.Create) — bound to ONE chain and ONE
//     token, named with a Label unique within the account, with ConfirmDetails set to true after the merchant checked the details at
//     the venue. It is born "unverified".
//  2. Send the proof: Payouts.Prepare with Purpose PayoutPurposeProof, sign, submit.
//     Once it is mined and the venue credited it, PayoutDestinations.Confirm marks the
//     destination "verified".
//  3. Pay out: Payouts.Prepare with an Amount (a human decimal, or PayoutAmountAll for
//     the balance minus the reserves kept back), verify, sign, submit. PrepareAndSubmit
//     and SignAndSubmit run the verify → sign → submit steps for a private key.
//
// The reserves are decided at payout time, not on the destination: by default Prepare
// keeps back the refund reserve (the refundable balance of the wallet's payments still
// inside their refund window) and, on a chain whose gas is paid in this very token
// (Arc's USDC), the gas reserve (the gas for those refunds and for the captures the
// wallet still owes). KeepRefundReserve / KeepGasReserve on PreparePayoutRequest opt
// out of one for that payout; PayoutDestinations.Reserves shows the figures beforehand.
//
// Every route here is the session wallet's (JWT), scoped to its account.

// Payout purposes (PreparePayoutRequest.Purpose, Payout.Purpose).
const (
	// PayoutPurposePayout moves the amount asked for (the default).
	PayoutPurposePayout = "payout"
	// PayoutPurposeProof moves the gateway's proof amount (1 token unit by default),
	// raised to the destination's MinAmount when that is higher.
	PayoutPurposeProof = "proof"
)

// PayoutAmountAll asks Prepare for the wallet's whole balance minus the reserves kept
// back (the refund reserve and, on a native-gas chain, the gas reserve and the transfer's
// own gas allowance) — PayoutReserves.Available, as PayoutDestinations.Reserves reports it.
const PayoutAmountAll = "all"

// Payout statuses (Payout.Status).
const (
	PayoutStatusPending   = "pending"
	PayoutStatusSubmitted = "submitted"
	PayoutStatusConfirmed = "confirmed"
	PayoutStatusFailed    = "failed"
)

// Payout destination statuses (PayoutDestination.Status).
const (
	PayoutDestinationStatusUnverified = "unverified"
	PayoutDestinationStatusVerified   = "verified"
	PayoutDestinationStatusDisabled   = "disabled"
)

// The text a merchant confirms when registering a destination, or when changing its
// minimum (ConfirmDetails on CreatePayoutDestinationRequest / UpdatePayoutDestinationRequest).
// The gateway records the version — never the text — in the destination.created /
// destination.min_amount_changed event as changes.confirmed_details {version, by, at}.
// A new wording gets a new version. Show PayoutDetailsConfirmationText to the merchant
// and set ConfirmDetails only on their explicit agreement.
const (
	PayoutDetailsConfirmationVersion = "details_v1"
	PayoutDetailsConfirmationText    = "I have checked the address, network, token and minimum deposit on the venue's deposit page and confirm they are correct. Funds sent to a wrong address or network, or below the venue's minimum, may be permanently lost and cannot be recovered by rail0."
)

// The venue's deposit minimum is a required, explicit answer on a new destination:
// a figure (MinAmount) OR the statement that there is none (NoMinimum), exactly one.
// Both errors are returned before any request, matching the gateway's 422 codes.
var (
	// ErrPayoutMinimumRequired: Create got neither MinAmount nor NoMinimum, or Create /
	// Update got MinAmount pointing to "" (gateway: minimum_required).
	ErrPayoutMinimumRequired = errors.New("rail0: the venue's deposit minimum is required: set MinAmount (base units) or NoMinimum=true when the venue has none")
	// ErrPayoutMinimumConflict: Create / Update got both MinAmount and NoMinimum=true
	// (gateway: minimum_conflict).
	ErrPayoutMinimumConflict = errors.New("rail0: MinAmount and NoMinimum=true are exclusive: set one of them")
)

// ErrPayoutLabelRequired: Create got a blank (empty or whitespace-only) Label, or Update
// got Label pointing to one (gateway: label_required). A destination always has a name,
// unique per account; the gateway trims it and checks the uniqueness itself.
var ErrPayoutLabelRequired = errors.New("rail0: a payout destination label is required: name it (unique within the account)")

// checkPayoutLabel refuses a blank label locally, as the gateway would (422
// label_required, after trimming). nil (Update leaving the label alone) passes.
func checkPayoutLabel(label *string) error {
	if label != nil && strings.TrimSpace(*label) == "" {
		return ErrPayoutLabelRequired
	}
	return nil
}

// checkPayoutMinimum applies the gateway's minimum rules locally so a request the
// gateway would refuse is never sent: a blank figure is minimum_required, a figure
// together with NoMinimum is minimum_conflict, and — when required (Create) — neither
// is minimum_required. The SDK never picks one for the merchant.
func checkPayoutMinimum(minAmount *Uint256String, noMinimum, required bool) error {
	switch {
	case minAmount != nil && *minAmount == "":
		return ErrPayoutMinimumRequired
	case minAmount != nil && noMinimum:
		return ErrPayoutMinimumConflict
	case required && minAmount == nil && !noMinimum:
		return ErrPayoutMinimumRequired
	}
	return nil
}

// PayoutDestination, Payout and PayoutEvent are generated from the gateway OpenAPI
// schema in types_gen.go.

// ── Destinations ─────────────────────────────────────────────────────────────

// PayoutDestinationsService manages the account's payout destinations
// (/payout_destinations, JWT).
type PayoutDestinationsService struct {
	http *httpClient
}

// ListPayoutDestinationsParams holds optional query parameters for
// PayoutDestinations.List.
type ListPayoutDestinationsParams struct {
	WalletID string // restrict to one wallet (uuid)
	Status   string // "unverified", "verified" or "disabled"
	Sort     string // sort fields: comma-separated, prefix with - for desc
	Page     int    // page number (1-based); 0 = use server default
	PerPage  int    // items per page; 0 = use server default
	// IncludeDeleted lists deleted destinations too (DeletedAt set); false = only live ones.
	IncludeDeleted bool
}

// List returns the account's payout destinations — every wallet's, not only the
// session's. Deleted destinations are left out unless IncludeDeleted. Paged like Payments.List (bare array, pagination in headers).
func (s *PayoutDestinationsService) List(ctx context.Context, params ...ListPayoutDestinationsParams) (*PaginatedResponse[PayoutDestination], error) {
	q := url.Values{}
	if len(params) > 0 {
		p := params[0]
		setNonEmpty(q, "wallet_id", p.WalletID)
		setNonEmpty(q, "status", p.Status)
		setPaging(q, p.Sort, p.Page, p.PerPage)
		if p.IncludeDeleted {
			q.Set("include_deleted", "true")
		}
	}
	return listPage[PayoutDestination](ctx, s.http, withQuery("/payout_destinations", q))
}

// CreatePayoutDestinationRequest is the body of PayoutDestinations.Create.
//
// The destination is bound to ONE chain and ONE token by design: an EVM address is the
// same string on every chain, but a venue credits only the network it issued the
// address for — USDC sent on another chain to that address is usually lost. Generate
// the deposit address at the venue WITH THE NETWORK SET TO ChainID.
type CreatePayoutDestinationRequest struct {
	// The wallet (uuid or address) that will sign transfers to it; must be the
	// session's own.
	WalletID string `json:"wallet_id"`
	// The chain the deposit address was issued for.
	ChainID int `json:"chain_id"`
	// The token's address on that chain.
	Token Address `json:"token"`
	// The venue's deposit address.
	Address Address `json:"address"`
	// The destination's name, REQUIRED and unique within the account (compared
	// case-insensitively, after trimming; a deleted destination frees its label). Always
	// sent: a blank one is refused before any request (ErrPayoutLabelRequired, gateway
	// 422 label_required); one another live destination of the account already has is
	// 409 payout_destination_label_taken.
	Label string `json:"label"`
	// The venue's deposit minimum in base units (digits only, below 2^120), read from its
	// deposit page. A payout below it is refused (payout_below_minimum) and the proof is
	// raised to it. EXACTLY ONE of MinAmount and NoMinimum=true is required; the SDK never
	// defaults either. Create refuses neither or a pointer to "" (ErrPayoutMinimumRequired)
	// and both (ErrPayoutMinimumConflict) before any request.
	MinAmount *Uint256String `json:"min_amount,omitempty"`
	// NoMinimum=true is the merchant's statement that the venue has no minimum deposit.
	// Exclusive with MinAmount (see above).
	NoMinimum bool `json:"no_minimum,omitempty"`
	// ConfirmDetails is the merchant's attestation, and the gateway refuses the request
	// (422 confirmation_required) unless it is true. It is ALWAYS sent, never defaulted
	// to true by the SDK: set it only after the merchant read and accepted the
	// details_v1 text (PayoutDetailsConfirmationText):
	//
	//	"I have checked the address, network, token and minimum deposit on the venue's
	//	deposit page and confirm they are correct. Funds sent to a wrong address or
	//	network, or below the venue's minimum, may be permanently lost and cannot be
	//	recovered by rail0."
	ConfirmDetails bool `json:"confirm_details"`
}

// Create registers a payout destination for the session's wallet
// (POST /payout_destinations). It is born "unverified": send the proof
// (Payouts.Prepare with PayoutPurposeProof) and Confirm once the venue credited it.
//
// Refused up front (422): the zero address, the wallet itself, and every contract the
// gateway knows on that chain (payout_destination_zero_address, _own_wallet,
// _is_contract); invalid_amount for a malformed MinAmount;
// minimum_required / minimum_conflict for the minimum; confirmation_required when
// ConfirmDetails is false; label_required for a blank Label. 409
// payout_destination_exists when the wallet already has a destination for this token and
// chain (one per payment method); 409 payout_destination_label_taken when another live
// destination of the account already has this label (case-insensitive).
//
// Checked before any request: a blank Label is ErrPayoutLabelRequired; neither MinAmount
// nor NoMinimum (or a blank MinAmount) is ErrPayoutMinimumRequired, both is
// ErrPayoutMinimumConflict.
func (s *PayoutDestinationsService) Create(ctx context.Context, req CreatePayoutDestinationRequest) (*PayoutDestination, error) {
	if err := checkPayoutLabel(&req.Label); err != nil {
		return nil, err
	}
	if err := checkPayoutMinimum(req.MinAmount, req.NoMinimum, true); err != nil {
		return nil, err
	}
	var out PayoutDestination
	if err := s.http.post(ctx, "/payout_destinations", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Get reads one payout destination (GET /payout_destinations/{id}). Another account's
// id answers 404 like an unknown one.
func (s *PayoutDestinationsService) Get(ctx context.Context, id string) (*PayoutDestination, error) {
	return getPayoutDestination(ctx, s.http, id)
}

// getPayoutDestination is Get without the service, so the payout signer can read the
// destination it verifies against without holding a second service.
func getPayoutDestination(ctx context.Context, h *httpClient, id string) (*PayoutDestination, error) {
	var out PayoutDestination
	if err := h.get(ctx, pathf("/payout_destinations/%s", id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdatePayoutDestinationRequest holds the fields PayoutDestinations.Update may change.
// A nil pointer leaves the field as it is.
type UpdatePayoutDestinationRequest struct {
	// A new name: never blank (a pointer to an empty or whitespace-only string is
	// ErrPayoutLabelRequired before any request, gateway 422 label_required) and unique
	// within the account like on Create (409 payout_destination_label_taken).
	Label *string `json:"label,omitempty"`
	// The venue's deposit minimum, base units; setting it also clears NoMinimum. A pointer
	// to "" is refused before any request (ErrPayoutMinimumRequired): NoMinimum=true is
	// how a minimum is removed. CHANGING it requires ConfirmDetails (422 confirmation_required otherwise, nothing written).
	// Raising it above the destination's latest proof takes the verification away: the
	// destination goes back to "unverified" and needs a new proof at the new minimum.
	MinAmount *Uint256String `json:"min_amount,omitempty"`
	// NoMinimum=true states that the venue has no minimum deposit and clears MinAmount;
	// false leaves things as they are. Never with MinAmount (ErrPayoutMinimumConflict,
	// before any request). CHANGING it requires ConfirmDetails.
	NoMinimum bool `json:"no_minimum,omitempty"`
	// ConfirmDetails must be true when the request changes MinAmount or NoMinimum
	// (re-sending the same value, and Label / Active, need nothing). Set
	// it only after the merchant accepted the details_v1 text (PayoutDetailsConfirmationText):
	//
	//	"I have checked the address, network, token and minimum deposit on the venue's
	//	deposit page and confirm they are correct. Funds sent to a wrong address or
	//	network, or below the venue's minimum, may be permanently lost and cannot be
	//	recovered by rail0."
	//
	// Omitted from the request when false.
	ConfirmDetails bool `json:"confirm_details,omitempty"`
	// false disables the destination, true re-enables it (a verified one stays verified).
	Active *bool `json:"active,omitempty"`
}

// Update changes a payout destination (PATCH /payout_destinations/{id}).
//
// A destination registered before the minimum was asked may have none stated (MinAmount
// empty and NoMinimum false in the response). It is not blocked; Update states it with
// MinAmount or NoMinimum=true (with ConfirmDetails).
//
// Only the destination's own wallet may edit or re-enable it; any wallet of the account
// may disable it (Active=false alone). Disabling settles its pending payout first: an
// unsigned one fails "cancelled", a signed one refuses the switch-off with 409
// payout_already_signed (resend it or let it settle, then disable). A deactivated
// account is read-only: every change is 403 account_deactivated.
func (s *PayoutDestinationsService) Update(ctx context.Context, id string, req UpdatePayoutDestinationRequest) (*PayoutDestination, error) {
	if err := checkPayoutLabel(req.Label); err != nil {
		return nil, err
	}
	if err := checkPayoutMinimum(req.MinAmount, req.NoMinimum, false); err != nil {
		return nil, err
	}
	var out PayoutDestination
	if err := s.http.patch(ctx, pathf("/payout_destinations/%s", id), req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Confirm records the merchant's attestation that the venue credited the proof
// transfer (POST /payout_destinations/{id}/confirm): the destination becomes
// "verified". The proof must be confirmed on-chain first (422
// payout_destination_proof_missing); a disabled destination is
// payout_destination_disabled.
func (s *PayoutDestinationsService) Confirm(ctx context.Context, id string) (*PayoutDestination, error) {
	var out PayoutDestination
	if err := s.http.post(ctx, pathf("/payout_destinations/%s/confirm", id), struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Delete soft-deletes a payout destination (DELETE /payout_destinations/{id}) and
// returns it with DeletedAt set and Status "disabled". The row is kept — its payouts and
// audit trail still name it, Get and Events still read it — but List leaves it out
// (unless IncludeDeleted), its address may be registered again and its label is free for
// another destination of the account.
//
// Its pending payout is settled first, as on a switch-off: an unsigned one fails
// "cancelled", a signed one refuses the delete with 409 payout_already_signed (resend it
// or let it settle, then delete). Only the destination's own wallet may delete it; an
// already deleted destination is 404, as is every further write to it.
func (s *PayoutDestinationsService) Delete(ctx context.Context, id string) (*PayoutDestination, error) {
	var out PayoutDestination
	if err := s.http.delete(ctx, pathf("/payout_destinations/%s", id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Reserves reports what a payout to the destination would keep back right now, and what
// it could move (GET /payout_destinations/{id}/reserves). Nothing is stored: the figures
// are computed from the wallet's payments and the chain's current fees (two chain reads),
// so they may differ by the time Prepare runs.
//
// RefundReserve (with RefundablePayments) is the refundable balance of the wallet's
// payments in this token still inside their refund window. GasReserve is the gas for
// those refunds and for the wallet's open authorizations plus BaseCaptures more captures,
// and GasAllowance the payout transfer's own fee — both only when NativeGas (the chain's
// gas is this very token, Arc's USDC), "0" elsewhere. Available is what PayoutAmountAll
// moves with both reserves kept (the default). Readable by every wallet of the account; a
// deleted destination still reads.
func (s *PayoutDestinationsService) Reserves(ctx context.Context, id string) (*PayoutReserves, error) {
	var out PayoutReserves
	if err := s.http.get(ctx, pathf("/payout_destinations/%s/reserves", id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListPayoutEventsParams holds optional query parameters for the payout audit trails
// (PayoutDestinations.Events, Payouts.Events).
type ListPayoutEventsParams struct {
	Page    int // page number (1-based); 0 = use server default (25 per page, capped at 100)
	PerPage int // items per page; 0 = use server default
}

// Events lists a destination's audit trail (GET /payout_destinations/{id}/events): its
// own events AND those of every payout made to it, newest first, paged.
func (s *PayoutDestinationsService) Events(ctx context.Context, id string, params ...ListPayoutEventsParams) (*PaginatedResponse[PayoutEvent], error) {
	return listPayoutEvents(ctx, s.http, pathf("/payout_destinations/%s/events", id), params...)
}

// ── Payouts ──────────────────────────────────────────────────────────────────

// PayoutsService prepares, submits and reads the account's payouts (/payouts, JWT).
type PayoutsService struct {
	http *httpClient
}

// ListPayoutsParams holds optional query parameters for Payouts.List.
//
// Status and Statuses combine as on ListPaymentsParams: the union is sent as one
// comma-separated `status=` value, matching any of them.
type ListPayoutsParams struct {
	DestinationID string   // only payouts to this destination (uuid)
	WalletID      string   // only payouts from this wallet (uuid)
	Status        string   // filter by one payout status
	Statuses      []string // filter by several payout statuses; unioned with Status
	Purpose       string   // "payout" or "proof"
	CreatedFrom   string   // only payouts created at/after this ISO-8601 time
	CreatedTo     string   // only payouts created at/before this ISO-8601 time
	Sort          string   // sort fields: comma-separated, prefix with - for desc
	Page          int      // page number (1-based); 0 = use server default
	PerPage       int      // items per page; 0 = use server default
	// Cursor and After are cursor paging, exactly as on ListPaymentsParams: Cursor asks for
	// the first page, After (the previous page's Meta.NextCursor) for the next ones.
	Cursor bool
	After  string
}

// List returns the account's payout history, newest first by default, paged like
// Payments.List (bare array, pagination in headers).
func (s *PayoutsService) List(ctx context.Context, params ...ListPayoutsParams) (*PaginatedResponse[Payout], error) {
	q := url.Values{}
	if len(params) > 0 {
		p := params[0]
		setNonEmpty(q, "destination_id", p.DestinationID)
		setNonEmpty(q, "wallet_id", p.WalletID)
		setNonEmpty(q, "status", statusFilter(p.Status, p.Statuses))
		setNonEmpty(q, "purpose", p.Purpose)
		setNonEmpty(q, "created_from", p.CreatedFrom)
		setNonEmpty(q, "created_to", p.CreatedTo)
		setPaging(q, p.Sort, p.Page, p.PerPage)
		setCursor(q, p.Cursor, p.After)
	}
	return listPage[Payout](ctx, s.http, withQuery("/payouts", q))
}

// All iterates over every payout the filters match, newest first, as Payments.All does:
// one page at a time, by cursor (no Page), an error yielded once at the end.
func (s *PayoutsService) All(ctx context.Context, params ...ListPayoutsParams) iter.Seq2[Payout, error] {
	var p ListPayoutsParams
	if len(params) > 0 {
		p = params[0]
	}
	if p.Page != 0 {
		return failedSeq[Payout](errAllWithPage)
	}
	p.Cursor = true
	return allByCursor(p.After, func(after string) (*PaginatedResponse[Payout], error) {
		q := p
		q.After = after
		return s.List(ctx, q)
	})
}

// PreparePayoutRequest is the body of Payouts.Prepare.
type PreparePayoutRequest struct {
	DestinationID string `json:"destination_id"`
	// PayoutPurposePayout (the default when empty) or PayoutPurposeProof.
	Purpose string `json:"purpose,omitempty"`
	// Required for a payout: a human decimal ("125.50") or PayoutAmountAll. Ignored for
	// a proof, whose amount the gateway sets.
	Amount string `json:"amount,omitempty"`
	// KeepRefundReserve and KeepGasReserve decide, for this payout only (purpose payout),
	// whether the refund reserve and the gas reserve are kept back in the wallet. nil =
	// omitted = the gateway default, kept. A pointer to false opts out: the wallet may
	// then lack the funds for a later refund (refund reserve) or the gas for a later
	// refund or capture (gas reserve, native-gas chains only). The payout records what it
	// kept back (Payout.RefundReserve, Payout.GasReserve).
	KeepRefundReserve *bool `json:"keep_refund_reserve,omitempty"`
	KeepGasReserve    *bool `json:"keep_gas_reserve,omitempty"`
	// MaxFeeWei is read by PrepareAndSubmit only and is never sent to the gateway: the most
	// the transfer's network fee may reach, as on PayoutTransferExpectation. nil = no check.
	MaxFeeWei *big.Int `json:"-"`
}

// Prepare builds the unsigned ERC-20 transfer for a payout (POST /payouts/prepare).
//
// The returned Payout carries UnsignedTransaction (JSON of an EIP-1559 transaction:
// `to` = the token, `data` = transfer(address,uint256), value 0) BESIDE its decoded
// intent (ChainID, Token, Address, Amount in base units). Never sign it blindly: check
// it with VerifyPayoutTransfer (or sign it with SignPayoutTransfer, which checks first),
// or let SignAndSubmit / PrepareAndSubmit do it. Then either Submit the signed bytes
// (the gateway broadcasts) or broadcast it yourself and report the hash with Submitted.
//
// One pending payout per destination: a re-prepare replaces it while unsigned (HTTP 200
// instead of 201); once a signature is stored it is refused with 409
// payout_already_signed — Resend that one instead. While a transfer from the same wallet
// in the same token is on its way (submitted, not yet confirmed or failed) every prepare,
// proof included, is refused with 409 payout_in_progress: the error Body names that payout
// in `payout_id`; follow it with WaitUntilSettled. Other refusals (422):
// payout_destination_unverified (an unverified destination takes the proof amount at
// most), payout_destination_disabled, payout_below_minimum, insufficient_balance (for
// PayoutAmountAll: nothing left after the reserves kept back), payout_limit_reached.
func (s *PayoutsService) Prepare(ctx context.Context, req PreparePayoutRequest) (*Payout, error) {
	var out Payout
	if err := s.http.post(ctx, "/payouts/prepare", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Get reads one payout (GET /payouts/{id}).
func (s *PayoutsService) Get(ctx context.Context, id string) (*Payout, error) {
	var out Payout
	if err := s.http.get(ctx, pathf("/payouts/%s", id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WaitUntilSettled reads the payout until it is "confirmed" or "failed" and returns it,
// with the same options, tolerated failures and *WaitTimeoutError as
// Payments.WaitUntilSettled. A failed payout is returned without an error: check Status,
// and ErrorCode / ErrorDetail.
func (s *PayoutsService) WaitUntilSettled(ctx context.Context, id string, opts ...WaitOptions) (*Payout, error) {
	return pollUntil(ctx, opts,
		func(ctx context.Context) (*Payout, error) { return s.Get(ctx, id) },
		func(p *Payout) bool { return p.Status == PayoutStatusConfirmed || p.Status == PayoutStatusFailed },
		func(last *Payout, timeout time.Duration, lastErr error) error {
			return &WaitTimeoutError{ID: id, Timeout: timeout, Payout: last, LastErr: lastErr}
		})
}

// Events lists a payout's audit trail (GET /payouts/{id}/events), newest first, paged.
func (s *PayoutsService) Events(ctx context.Context, id string, params ...ListPayoutEventsParams) (*PaginatedResponse[PayoutEvent], error) {
	return listPayoutEvents(ctx, s.http, pathf("/payouts/%s/events", id), params...)
}

// Submit hands the signed transfer to the gateway, which stores it and broadcasts it
// (POST /payouts/{id}/submit; HTTP 202, now "submitted").
//
// The signed bytes and their hash are stored BEFORE the broadcast, so from here on the
// payout is Signed and carries its TransactionHash whatever the node answers. A node
// refusal is a 502 whose code names the reason (insufficient_gas_funds, …) and leaves
// the payout "pending": Resend it. Different bytes for a payout that already holds a
// signature are refused 409 payout_already_signed. Sign with SignPayoutTransfer.
func (s *PayoutsService) Submit(ctx context.Context, id string, signedTransaction string) (*Payout, error) {
	var out Payout
	body := SubmitTransactionRequest{SignedTransaction: signedTransaction}
	if err := s.http.post(ctx, pathf("/payouts/%s/submit", id), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Submitted reports a transfer the wallet signed and broadcast itself
// (POST /payouts/{id}/submitted; HTTP 202). A hash a node already knows must be THIS
// transfer — from the wallet, to the token, this amount to this destination
// (foreign_transfer_hash otherwise); one no node has seen yet is accepted and settled
// from its receipt. Also accepts a LATE hash for a payout that failed
// submission_timeout or dropped (a sped-up or replaced transaction), which puts it back
// to "submitted". A hash another payout records is 409 payout_hash_in_use.
func (s *PayoutsService) Submitted(ctx context.Context, id string, transactionHash string) (*Payout, error) {
	var out Payout
	body := SubmitByHashRequest{TransactionHash: transactionHash}
	if err := s.http.post(ctx, pathf("/payouts/%s/submitted", id), body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Resend re-broadcasts the signed transfer a Submit stored (POST /payouts/{id}/resend;
// HTTP 202): the same bytes, so the same nonce and hash — it can be mined once at most.
// 422 payout_not_signed when nothing is stored (Submit first).
func (s *PayoutsService) Resend(ctx context.Context, id string) (*Payout, error) {
	var out Payout
	if err := s.http.post(ctx, pathf("/payouts/%s/resend", id), struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Cancel fails a pending payout the wallet has not signed (POST /payouts/{id}/cancel):
// it becomes "failed" with ErrorCode "cancelled" and the destination is free for a new
// prepare. A signed one is refused 409 payout_already_signed — its transaction may
// still be mined; resend it and let it settle.
func (s *PayoutsService) Cancel(ctx context.Context, id string) (*Payout, error) {
	var out Payout
	if err := s.http.post(ctx, pathf("/payouts/%s/cancel", id), struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PayoutSubmitError is returned by SignAndSubmit and PrepareAndSubmit when the SUBMIT
// failed: the transfer was signed and handed to the gateway, so it may be on its way
// even though no answer came back (a timeout, a cut connection, a 5xx). Every other
// error of the two means nothing was signed.
//
// PayoutID is what to look at before sending anything again: Payouts.Get says whether
// the payout is submitted, signed and waiting (Resend it) or still unsigned (the submit
// never landed). The gateway refuses another prepare while the first payout is signed or
// on its way (409 payout_already_signed, payout_in_progress), but no longer once it is
// confirmed: preparing another one then pays twice.
//
// It wraps the cause, so errors.As still finds an *APIError.
type PayoutSubmitError struct {
	PayoutID string
	Err      error
}

func (e *PayoutSubmitError) Error() string {
	return fmt.Sprintf("rail0: submit payout %s: %v", e.PayoutID, e.Err)
}

func (e *PayoutSubmitError) Unwrap() error { return e.Err }

// SignAndSubmit verifies a prepared payout's transfer, signs it with privateKey and
// submits it (the gateway broadcasts). It is the prepare → verify → sign → submit
// sequence minus the prepare; PrepareAndSubmit adds that.
//
// What the transfer is held to is NOT read from the prepare response: the destination
// is fetched again (PayoutDestinations.Get) and the transaction must be exactly
// transfer(destination.Address, payout.Amount) on destination.Token, on
// destination.ChainID, value 0, sent from the key's own address (VerifyPayoutTransfer).
// A destination swapped for another address, token or chain is refused before the key
// touches anything. The amount is the payout's own (its decoded intent); to also hold it
// to an amount you typed, or to cap the network fee, use PrepareAndSubmit or
// SignPayoutTransfer with your own expectation.
//
// A payout that is not "pending", or already Signed, is refused without a request: a
// signed one is Resend's (its bytes may already be in a mempool). A 502 from Submit
// leaves the payout pending and signed — Resend it. A failed Submit is returned as a
// *PayoutSubmitError, which names the payout to check.
func (s *PayoutsService) SignAndSubmit(ctx context.Context, payout *Payout, privateKey []byte) (*Payout, error) {
	signer, err := NewKeySigner(privateKey)
	if err != nil {
		return nil, err
	}
	return s.SignAndSubmitWith(ctx, payout, signer)
}

// SignAndSubmitWith is SignAndSubmit for a key held elsewhere (see Signer).
func (s *PayoutsService) SignAndSubmitWith(ctx context.Context, payout *Payout, signer Signer) (*Payout, error) {
	return s.signAndSubmit(ctx, payout, signer, nil)
}

func (s *PayoutsService) signAndSubmit(ctx context.Context, payout *Payout, signer Signer, maxFeeWei *big.Int) (*Payout, error) {
	if payout == nil {
		return nil, errors.New("rail0: SignAndSubmit: payout is nil")
	}
	if payout.Status != "" && payout.Status != PayoutStatusPending {
		return nil, fmt.Errorf("rail0: payout %s is %s, not pending: nothing to sign", payout.ID, payout.Status)
	}
	if payout.Signed {
		return nil, fmt.Errorf("rail0: payout %s already holds a signed transaction: resend it (Payouts.Resend) instead of signing again", payout.ID)
	}
	if payout.UnsignedTransaction == "" {
		return nil, fmt.Errorf("rail0: payout %s carries no unsigned_transaction (prepare it first)", payout.ID)
	}
	if payout.DestinationID == "" {
		return nil, refuse("payout %s names no destination, so its transfer cannot be checked", payout.ID)
	}
	dest, err := getPayoutDestination(ctx, s.http, payout.DestinationID)
	if err != nil {
		return nil, fmt.Errorf("rail0: read payout destination %s: %w", payout.DestinationID, err)
	}
	want := PayoutTransferExpectationFor(dest, payout.Amount)
	want.MaxFeeWei = maxFeeWei
	signed, err := SignPayoutTransferWith(ctx, payout.UnsignedTransaction, signer, want)
	if err != nil {
		return nil, err
	}
	out, err := s.Submit(ctx, payout.ID, signed)
	if err != nil {
		return nil, &PayoutSubmitError{PayoutID: payout.ID, Err: err}
	}
	return out, nil
}

// PrepareAndSubmit prepares a payout or a proof, verifies the transfer, signs it with
// privateKey and submits it — the whole cash-out step for a key held locally. It
// returns the submitted payout ("submitted", with its TransactionHash).
//
// On top of SignAndSubmit's checks it holds the prepared payout to the request: the
// same destination and purpose, and — for a payout with a decimal Amount (not
// PayoutAmountAll) — the same base units, scaled by the token's decimals from the
// public token catalog. A proof's and an "all" payout's amount are the gateway's to
// compute, so for those the payout's own amount is the one checked against the
// calldata. req.MaxFeeWei, when set, also caps the network fee.
//
// When anything between the prepare and the submit fails, the prepared (unsigned) payout
// stays pending on the gateway: prepare again (it is replaced) or Cancel it. When the
// SUBMIT fails the transfer may have gone out: the error is a *PayoutSubmitError, and
// calling PrepareAndSubmit again before checking its PayoutID can pay twice.
func (s *PayoutsService) PrepareAndSubmit(ctx context.Context, req PreparePayoutRequest, privateKey []byte) (*Payout, error) {
	signer, err := NewKeySigner(privateKey)
	if err != nil {
		return nil, err
	}
	return s.PrepareAndSubmitWith(ctx, req, signer)
}

// PrepareAndSubmitWith is PrepareAndSubmit for a key held elsewhere (see Signer).
func (s *PayoutsService) PrepareAndSubmitWith(ctx context.Context, req PreparePayoutRequest, signer Signer) (*Payout, error) {
	// Fail on a bad signer before the gateway builds anything.
	if _, err := addressOf(signer); err != nil {
		return nil, err
	}
	payout, err := s.Prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(payout.DestinationID, req.DestinationID) {
		return nil, refuse("the prepared payout is for destination %s but you asked for %s", payout.DestinationID, req.DestinationID)
	}
	wantPurpose := req.Purpose
	if wantPurpose == "" {
		wantPurpose = PayoutPurposePayout
	}
	if payout.Purpose != wantPurpose {
		return nil, refuse("the prepared payout is a %s but you asked for a %s", payout.Purpose, wantPurpose)
	}
	if wantPurpose == PayoutPurposePayout && !strings.EqualFold(strings.TrimSpace(req.Amount), PayoutAmountAll) {
		units, err := s.expectedPayoutUnits(ctx, payout, req.Amount)
		if err != nil {
			return nil, err
		}
		if units != payout.Amount {
			return nil, refuse("the prepared payout moves %s base units but you asked for %s (%s)", payout.Amount, req.Amount, units)
		}
	}
	return s.signAndSubmit(ctx, payout, signer, req.MaxFeeWei)
}

// expectedPayoutUnits scales the human amount the caller typed by the token's decimals,
// read from the public catalog (GET /tokens?chain_id=) rather than from the prepare
// response. Fail-closed: a token missing from the catalog refuses.
func (s *PayoutsService) expectedPayoutUnits(ctx context.Context, payout *Payout, amount string) (string, error) {
	tokens, err := (&TokensService{http: s.http}).List(ctx, ListTokensParams{ChainID: payout.ChainID})
	if err != nil {
		return "", fmt.Errorf("rail0: read the token catalog: %w", err)
	}
	for _, t := range tokens {
		if t.ChainID == payout.ChainID && strings.EqualFold(string(t.Address), string(payout.Token)) {
			units, err := ToBaseUnits(amount, t.Decimals)
			if err != nil {
				return "", refuse("amount %q: %w", amount, err)
			}
			return units, nil
		}
	}
	return "", refuse("token %s on chain %d is not in the catalog, so the payout amount cannot be checked", payout.Token, payout.ChainID)
}

// ── shared list plumbing ─────────────────────────────────────────────────────

// listPayoutEvents reads one page of a payout audit trail.
func listPayoutEvents(ctx context.Context, h *httpClient, path string, params ...ListPayoutEventsParams) (*PaginatedResponse[PayoutEvent], error) {
	q := url.Values{}
	if len(params) > 0 {
		setPaging(q, "", params[0].Page, params[0].PerPage)
	}
	return listPage[PayoutEvent](ctx, h, withQuery(path, q))
}

// listPage GETs a collection endpoint (bare JSON array, pagination in the response
// headers) and wraps it as a PaginatedResponse, as Payments.List does.
func listPage[T any](ctx context.Context, h *httpClient, path string) (*PaginatedResponse[T], error) {
	var data []T
	hdr, err := h.getList(ctx, path, &data)
	if err != nil {
		return nil, err
	}
	return &PaginatedResponse[T]{Data: data, Meta: pageMetaFromHeaders(hdr)}, nil
}

func setNonEmpty(q url.Values, key, v string) {
	if v != "" {
		q.Set(key, v)
	}
}

func setPaging(q url.Values, sort string, page, perPage int) {
	setNonEmpty(q, "sort", sort)
	if page > 0 {
		q.Set("page", strconv.Itoa(page))
	}
	if perPage > 0 {
		q.Set("per_page", strconv.Itoa(perPage))
	}
}
