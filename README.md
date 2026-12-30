# rail0-go

Go SDK for the [RAIL0](https://github.com/commercelayer/rail0) stablecoin payment gateway.

RAIL0 is an immutable EVM smart contract that brings the authorize → capture → refund lifecycle of card networks to stablecoin payments — no intermediaries, no protocol fees, no permission required. This SDK is a REST client for the RAIL0 gateway that sits in front of the contract.

## Requirements

Go ≥ 1.26

## Installation

```bash
go get github.com/commercelayer/rail0-go
```

## Gateways and API reference

| Gateway | Base URL | Network |
| --- | --- | --- |
| Test | `https://api.stg.rail0.xyz` | Arc Testnet (`5042002`), test funds only. Its data may be reset |
| Production | `https://api.rail0.xyz` | Arc (`5042`). **Not open yet**: the address does not answer |

The examples below use the production address. To run them today, use the test one, for the
base URL and for the sign-in `domain` (`api.stg.rail0.xyz`), with chain id `5042002`; USDC has
the same address on both networks. Test USDC, which also pays the network fees on Arc, comes
from [Circle's faucet](https://faucet.circle.com).

Every gateway publishes its full API reference, an OpenAPI 3 schema with all the routes, fields
and error codes, at `/openapi.json`
([test gateway](https://api.stg.rail0.xyz/openapi.json)): open it in any OpenAPI viewer.

## Quick start

`/payments`, `/accounts`, and `/analytics` are SIWE-gated, so log in first. `Auth.Login`
runs the full SIWE flow with a local private key and **stashes the JWT on the same
client**, so every subsequent call is authenticated — no manual header wiring.

`Auth.Logout` ends the session for real: the gateway records the token's `jti` in
its denylist, so the JWT stops being accepted **before** its `exp`, and the client
drops it locally. Discarding a stored token without this leaves a bearer
credential valid for the rest of its lifetime — whoever holds a copy keeps the
session — so revoke before discarding, and before pointing a client at a
different gateway. Check `Revoked`: `false` means the gateway accepted the request
but could not record the revocation, and the token is still usable until `exp`.

`Auth.RevokeAll` is the other question, and `Logout` cannot answer it: `Logout` is
per **token**, so an address with five live sessions needs five tokens you do not
have. `RevokeAll` is per **address** and reaches the ones you never saw — including
any an attacker is holding — which makes it the call for a key you no longer trust.
It is authorized by a **fresh SIWE proof** of the address, not by the session —
whoever reacts to a leaked key holds the wallet, not the stolen token — so it takes
the private key and the gateway host, like `Login`, and signs a message carrying its
own statement ("Sign out of RAIL0 everywhere"), which a login proof cannot replay.
The gateway records a cutoff **instant** rather than enumerating tokens, so a session
minted a moment before the call is refused by its own `iat`. `CutoffAt` carries that
instant and is the field worth logging: it says exactly which sessions died, which a
boolean cannot. The cutoff includes the caller's own session, so the local token is
cleared and the client signs in again afterwards.

```go
res, err := client.Auth.RevokeAll(ctx, key, "api.rail0.xyz")
// res.RevokedAll, res.CutoffAt
```

`Auth.Revoke(ctx, token)` revokes a token this client does **not** carry — one kept
by a script, a backend, another machine, or found in a log — like Commerce Layer's
`POST /oauth/revoke` (RFC 7009). The token itself is the proof, so no session is
needed, and the client's own token is left alone. The effect is a logout with that
token (`401 token_revoked` from then on; a write-mode token also ends the session it
was minted from). It returns `nil` for an expired, malformed, foreign or
already-revoked token too, so it cannot be used to probe which tokens are live; the
error to handle is `503 token_store_unavailable`, which means the token is still
valid — retry.

```go
err := client.Auth.Revoke(ctx, leakedToken)
```

```go
client := rail0.NewClient(rail0.ClientOptions{BaseURL: "https://api.rail0.xyz"})
ctx := context.Background()

// Authenticate (SIWE): this client is now authorized for the gated endpoints.
key, _ := rail0.HexToPrivateKey("0x…") // the buyer's key: a payment is created by its payer
buyer, _ := rail0.SignerAddress(key)
auth, _ := client.Auth.Login(ctx, key, "api.rail0.xyz")
_ = auth.AccountID // "" for an account-less session (auth.Name too); auth.Admin is true only for an operator

// Discover the wallets the merchant accepts payments on (public) and pick one
wallets, _ := client.PaymentMethods.List(ctx, rail0.PaymentMethodsQuery{AccountID: merchantAccountID})
w := wallets[0]
tk := w.Tokens[0].Token // one of its accepted tokens (token/chain)

// Create a payment (flat params)
resp, _ := client.Payments.Create(ctx, rail0.CreatePaymentRequest{
    ChainID: tk.ChainID,
    Mode:    "authorize",
    Amount:  "50.00", // human decimal amount
    Token:   string(tk.Address),
    Payer:   buyer, // must be the signed-in address
    Payee:   w.Address,
})
```

### A full payment, buyer and merchant

Each party has its own client and its own session: only the payer may create the payment,
only the payee may authorize and capture it. Every on-chain operation is prepared by the
gateway, checked and signed here, submitted, then waited for.

```go
// pay takes two signed-in clients: buyer with buyerKey, merchant with merchantKey.
func pay(ctx context.Context, buyer, merchant *rail0.Client, buyerKey, merchantKey []byte) error {
    const usdc, amount = "0x3600000000000000000000000000000000000000", "50.00"
    payer, err := rail0.SignerAddress(buyerKey)
    if err != nil {
        return err
    }
    payee, err := rail0.SignerAddress(merchantKey)
    if err != nil {
        return err
    }

    // 1. The buyer creates the payment and signs it: nothing moves yet.
    payment, err := buyer.Payments.Create(ctx, rail0.CreatePaymentRequest{
        ChainID: 5042, // Arc; Arc Testnet is 5042002
        Mode:    "authorize", Amount: amount, Token: usdc, Payer: payer, Payee: payee,
    })
    if err != nil {
        return err
    }
    id := payment.Rail0Id
    want, err := rail0.PayloadExpectationFor(payment, amount)
    if err != nil {
        return err
    }
    sig, err := rail0.SignSigningPayloadFor(payment.SigningPayload, buyerKey, want)
    if err != nil {
        return err
    }
    _, err = buyer.Payments.Sign(ctx, id, rail0.PayerSignatureRequest{Signature: rail0.PackSignature(sig)})
    if err != nil {
        return err
    }

    // 2. The merchant authorizes: the funds move to escrow.
    tx, err := merchant.Payments.AuthorizePrepare(ctx, id)
    if err != nil {
        return err
    }
    raw, err := rail0.SignTransactionFor(tx.UnsignedTransaction, merchantKey,
        rail0.TxExpectation{Payment: payment, Operation: "authorize"})
    if err != nil {
        return err
    }
    _, err = merchant.Payments.Authorize(ctx, id, rail0.SubmitTransactionRequest{SignedTransaction: raw})
    if err != nil {
        return err
    }
    settled, err := merchant.Payments.WaitUntilSettled(ctx, id)
    if err != nil {
        return err
    }
    if settled.Status != "authorized" { // settled is not successful
        return fmt.Errorf("not authorized: %s", settled.LastErrorCode)
    }

    // 3. The merchant captures, all or in part: escrow to merchant.
    tx, err = merchant.Payments.CapturePrepare(ctx, id, amount)
    if err != nil {
        return err
    }
    raw, err = rail0.SignTransactionFor(tx.UnsignedTransaction, merchantKey,
        rail0.TxExpectation{Payment: payment, Operation: "capture", Amount: amount})
    if err != nil {
        return err
    }
    _, err = merchant.Payments.Capture(ctx, id, rail0.SubmitTransactionRequest{SignedTransaction: raw})
    if err != nil {
        return err
    }
    settled, err = merchant.Payments.WaitUntilSettled(ctx, id)
    if err != nil {
        return err
    }
    fmt.Println(settled.Status) // captured
    return nil
}
```

The same flow as a program is in
[`examples/01-authorize-and-capture`](examples/01-authorize-and-capture/main.go). For a
charge, a void, a release, a refund and a dispute see [Payments](#payments).

Already hold a JWT? Seed it with the `Token` option (or `client.SetToken(jwt)` later),
instead of running the SIWE flow:

```go
client := rail0.NewClient(rail0.ClientOptions{
    BaseURL: "https://api.rail0.xyz",
    Token:   "<jwt>", // sent as Authorization: Bearer <jwt> on every request
})
```

## Client services

| Service | Description |
|---------|-------------|
| `client.Auth` | SIWE authentication |
| `client.Health` | Gateway health check |
| `client.Chains` | Public blockchain catalog |
| `client.Tokens` | Public token catalog |
| `client.Wallets` | Wallet management under `/accounts/:id/wallets` (JWT) |
| `client.PaymentMethods` | Public discovery of a merchant's accepted wallets/tokens (`GET /payment_methods`, no JWT) |
| `client.Payments` | Full payment lifecycle |
| `client.Disputes` | Every dispute across the caller's payments (JWT) |
| `client.Accounts` | The merchant account's own profile: read and update (JWT) |
| `client.Events` | The account's event feed, polled (`GET /events`, JWT, own account) |
| `client.Analytics` | Merchant sales analytics (JWT + account) |
| `client.Webhooks` | Webhook subscription management (JWT) |
| `client.PayoutDestinations` | Deposit addresses the merchant cashes out to: register, verify, edit, delete, reserves (JWT) |
| `client.Payouts` | Merchant cash-out transfers: prepare, verify, sign, submit (JWT) |
| `client.Admin` | The operator's cross-account routes: diagnostics, stuck transactions, sync errors, webhook subscriptions and their circuit reset, deliveries, disputes, audit log, accounts (search, exposure, switch off and on), wallet usage, onboarding requests, the operator role (list, grant, revoke), the configuration and the chain catalogue, every account's payouts (read-only), write mode (JWT with the operator grant) |

Every id a method puts in the URL path (payment, transaction, account, wallet, token, webhook, callback ids and operation names) is percent-escaped as **one path segment**, so an id containing `/`, `?`, `#` or spaces can never address a different route than the method names. An id that is empty or exactly `.` / `..` — the segments escaping cannot neutralise — is rejected with an error before any request is sent.

## Authentication (SIWE)

```go
// 1. Get a nonce (POST /auth/nonces)
nonce, _ := client.Auth.GetNonce(ctx)
_ = nonce.Nonce // embed in the SIWE message

// 2. Build + sign the EIP-4361 message, then verify (POST /auth)
resp, _ := client.Auth.Verify(ctx, rail0.AuthRequest{
    Message:   siweMessage,
    Signature: "0x...",
})
// Verify (and Login) stash resp.Token on this client automatically — the SAME
// client is now authenticated for the gated endpoints. The response also carries
// Address, AccountID and Name ("" for an account-less session), ExpiresAt, and
// Admin (true only for an account holding the operator grant; visibility only —
// the gateway re-checks it on every request).

// Or do the whole flow with a raw private key:
resp, _ = client.Auth.Login(ctx, privKeyBytes, "api.rail0.xyz")

// Login embeds SIWE chain id 1 by default. The gateway also accepts the id of any
// chain it has active (GET /blockchains), e.g. the network the wallet is on:
resp, _ = client.Auth.Login(ctx, privKeyBytes, "api.rail0.xyz", 5042002)

// The same SIWE handshake, without logging in, produces a proof-of-ownership of
// an address for Wallets.Create (see "Wallets" below; adding a wallet is
// currently unavailable on the gateway). ProveAddress fetches a
// nonce and signs with the given key, but does NOT touch the client's token. The
// message carries the WALLET-LINK statement, not the login one — see below:
proof, _ := client.Auth.ProveAddress(ctx, walletKeyBytes, "api.rail0.xyz")
```

The JWT lives on the shared transport, so all services see it at once. Set it three
ways — the `Token` client option, `client.SetToken(jwt)` at any time (pass `""` to
clear), or automatically via `Auth.Login` / `Auth.Verify`. A per-request header still
overrides it.

```go
client.SetToken(resp.Token) // apply a token to an already-built client
```

**Signing up.** A merchant account starts from a request and is created when its emailed
link is claimed with the wallet the request names. Both calls are sent without the
client's session, whatever it holds.

```go
// The gateway emails a link; Status is always "check_your_email".
// 404 where the gateway has self-service sign-up switched off.
_, err := client.Auth.Signup(ctx, rail0.SignupRequest{
    Name: "My shop", Email: "me@example.com", Address: walletAddress,
})

// linkToken is what follows the "#" in the link (a sign-up's or an operator's invite);
// termsVersion is the version of the terms the merchant accepted. The key must be the
// one of the wallet in the request. The client then holds the account's session.
session, err := client.Auth.ClaimWithKey(ctx, key, "app.rail0.xyz", linkToken, termsVersion)
```

With a wallet that signs elsewhere, use `Auth.Claim` with a SIWE message whose statement is
`Claim this RAIL0 merchant account with this wallet`.

## Catalog (public)

```go
chains, _ := client.Chains.List(ctx)                                      // GET /blockchains; chains[i].Contract is the active RAIL0 deployment (Address, Version)
tokens, _ := client.Tokens.List(ctx, rail0.ListTokensParams{ChainID: 8453}) // GET /tokens?chain_id=8453
```

`rail0.ResolveChain(chains, ref)` picks one chain by numeric id (`"5042002"`) or by
`Slug` (`"arc"`, case-insensitive — shared by a chain's testnet and mainnet, unique on one
gateway); it errors with the available slugs when nothing matches. `PublicRPCURLs` lists
keyless RPC endpoints, in failover order, for reading the chain directly.

### Settlement time

Every chain carries `Settlement` — how long an operation has taken to settle **on
this gateway**: p50/p90 seconds from broadcast to confirmation over the trailing
`WindowDays`, end-to-end (chain finality plus the gateway/indexer pipeline), so it
is what a caller polling a payment actually waits for. The object is always
present; `P50Seconds`/`P90Seconds` are `*int` and **nil** while `SampleSize` is
below the gateway's minimum sample (20). Use it as a wait-deadline hint — a small
multiple of the p90 — and keep a fixed fallback for nil:

```go
deadline := 15 * time.Minute // fallback while the chain has too few samples
if p90 := chain.Settlement.P90Seconds; p90 != nil {
    deadline = max(3*time.Duration(*p90)*time.Second, time.Minute)
}
```

It is a long-window capacity figure, not a live "confirms are slow right now" alarm.

## Health

```go
h, _ := client.Health.Get(ctx) // GET /health
fmt.Println(h.Status, h.ActiveChains)
```

The endpoint is public and token-blind: every caller gets the same body, whether or
not the client carries a session. `Status` is `"ok"`, `"degraded"` (database fine,
workers not — the only thing that produces it) or `"error"` (database down, the
only case that also returns HTTP 503). The worker-fleet detail is operator-only, on
the gateway's `/admin/health` ([`client.Admin.Health`](#operator-admin)). On that 503, `Get` returns the
report **and** the `*APIError`: checking `err` alone still treats it as a failure, and the
report says what failed (it used to be dropped, leaving an error that read "HTTP 503").

## Wallets (under accounts, JWT)

All wallet endpoints are behind SIWE — a merchant manages **its own** wallets
here. The list endpoint returns the account's wallets, each with its token
holdings nested under `Tokens` (`rail0.WalletWithTokens`) — a wallet with no
tokens is still returned (`Tokens` empty), never omitted. Single-get/create/
update return the plain `rail0.Wallet`. (Buyer-facing discovery of a merchant's
wallets is public and lives on `client.PaymentMethods`, below.)

**A session is bound to the wallet it signed in with.** Reads (`List`, `Get`,
`Balances`) are account-wide, but `Update`, `Delete` and the token calls act only on
the session's own wallet: another wallet of the same account is refused 403
`not_your_wallet`. An operator session is exempt.

**Switching a wallet back on.** Every switch-off records who did it in
`Wallet.DeactivatedBy`: `"owner"` (a session signed in with that wallet) or
`"operator"` (an operator session); empty while active, and on a switch-off older
than the record. A deactivated wallet's session is read-only (403
`wallet_deactivated`) except for one write: `Update` with `Active: &true` on its
**own** wallet, which switches it back on when its owner switched it off. A wallet
an operator switched off (or with no `DeactivatedBy`) is refused 403
`wallet_deactivated_by_operator`: an operator's switch-off revokes the key, so only
an operator lifts it. The flip side: a wallet its owner switched off can be switched
back on by whoever holds its key, so a definitive revocation (a leaked key) must
come from an operator.

**Adding a wallet is currently unavailable.** The gateway answers every
`Wallets.Create` with 403 `wallet_add_unavailable`; it returns with the merchant
wallet-management section, which keeps the request shape and the proof below.

```go
// List wallets, each with its tokens nested. ChainID/TokenSymbol restrict the
// nested tokens (the wallet is still returned, possibly with no tokens); Active
// filters the wallets.
active := true
wallets, _ := client.Wallets.List(ctx, accountID, rail0.ListWalletsParams{
    ChainID:     8453,
    TokenSymbol: "USDC",
    Active:      &active,
    Sort:        "-created_at",
})
// wallets.Data[i].Tokens[j].Token.Symbol

// Get a single wallet by id or 0x address (address is unique per account)
w, _ := client.Wallets.Get(ctx, accountID, "0xABC…")

// Create a wallet (currently unavailable: 403 wallet_add_unavailable) — requires a
// SIWE proof-of-ownership of the address being
// added. Build it with Auth.ProveAddress using the KEY OF THAT ADDRESS (the same
// handshake as login; it fetches a nonce and signs, but does NOT log the client
// in). The added address need not equal the session address — a merchant may
// register several payee wallets — but you must hold each added address's key.
proof, _ := client.Auth.ProveAddress(ctx, walletKeyBytes, "api.rail0.xyz")
w, _ := client.Wallets.Create(ctx, accountID, rail0.CreateWalletRequest{
    Address:   "0xABC...",
    Message:   proof.Message,
    Signature: proof.Signature,
    Label:     "Treasury",
})
```

**The proof is purpose-bound, and a login proof will not do.** The gateway pins each
endpoint to one SIWE statement and refuses the other with 422 `siwe_purpose_mismatch`:

| Endpoint | Statement |
|---|---|
| `POST /auth` | `Sign in to RAIL0` |
| `POST /accounts/:id/wallets` | `Add this wallet to your RAIL0 account` |

That is a security boundary rather than a label: a login signature is handed out on
every sign-in, so a wallet-link endpoint that accepted one would let anyone holding a
captured login proof bind that address to their **own** account. `Login` and
`ProveAddress` each pick the right statement; there is nothing to choose at the call site.

```go

// Update a wallet (label / active) — the session's own wallet only (403 not_your_wallet)
client.Wallets.Update(ctx, accountID, w.ID, rail0.UpdateWalletRequest{Label: "Main"})

// Delete a wallet — a soft delete: it deactivates (same as Active=false), the row stays.
// The account's only active wallet is refused with 422 last_active_wallet (login
// resolves the account from a wallet): another wallet must be active first.
client.Wallets.Delete(ctx, accountID, w.ID)

// Switch it back on — from its own session, when its owner switched it off
// (w.DeactivatedBy == "owner"); 403 wallet_deactivated_by_operator otherwise.
on := true
client.Wallets.Update(ctx, accountID, w.ID, rail0.UpdateWalletRequest{Active: &on})

// What the wallet ACCEPTS — this is what drives the public /payment_methods and
// gates payment creation: a wallet with no active holding is invisible to buyers
// and unusable as a payee. AddToken is an upsert on (wallet, token), so a
// previously-disabled holding is reactivated rather than duplicated. Like Update
// and Delete, the token calls act only on the session's own wallet.
isDefault := true
holding, _ := client.Wallets.AddToken(ctx, accountID, w.ID, rail0.AddWalletTokenRequest{
    ChainID: 84532,
    Token:   "0x036CbD53842c5426634e7929541eC2318f3dCF7e",
    Default: &isDefault, // at most one default per wallet; setting it clears the others
})

// The handle for the three calls below is the TOKEN's UUID (holding.TokenID),
// not an id of the holding row — the gateway looks the holding up by (wallet, token).
client.Wallets.DisableToken(ctx, accountID, w.ID, holding.TokenID) // returns the holding
client.Wallets.EnableToken(ctx, accountID, w.ID, holding.TokenID)  // 404 if none exists
client.Wallets.RemoveToken(ctx, accountID, w.ID, holding.TokenID)  // soft delete, 204

// Read a wallet's live on-chain balances (one entry per chain; each carries the
// native balance and active token balances, or a per-chain Error if that RPC was
// unreachable). Filters are optional.
bal, _ := client.Wallets.Balances(ctx, accountID, walletID, rail0.WalletBalancesParams{
    ChainID:     84532,
    TokenSymbol: "USDC",
})
for _, c := range bal.Balances {
    if c.Error.Code != "" {
        continue // RPC unreachable for this chain
    }
    fmt.Println(c.ChainID, c.Native.Amount, len(c.Tokens))
}
```

## Pagination

Every `PaginatedResponse[T]` carries `Data` and `Meta`. `Meta` is `{Page, PerPage, Total, TotalPages, Links, NextCursor}`.

`Page` is 1-based and bounded to `1..1,000,000`; a value outside that range is refused
with `400` `validation_failed` rather than clamped. `PerPage` is capped at 100.

`TotalPages` is **zero** for an empty collection — "no pages" is what there are, so a pager rendered off it renders none. `Links` comes from the `Link` header: `First` and `Last` are always present, `Prev` and `Next` only where they exist, and all four are empty when the collection is. The URIs are **relative** (path + query) and resolve against the URL you requested — the gateway emits them that way so they cannot advertise the wrong scheme through a TLS-terminating proxy.

```go
page, _ := client.Payments.List(ctx, rail0.ListPaymentsParams{PerPage: 100})
for page.Meta.Links.Next != "" {
    page, _ = client.Payments.List(ctx, rail0.ListPaymentsParams{Page: page.Meta.Page + 1, PerPage: 100})
}
```

To read every row, range over `All` (`Payments`, `Payouts`, `Events`). It takes the filters
of `List`, reads one page at a time as the loop goes on, and walks by cursor, so it takes no
`Page`. An error is yielded once and ends the loop: the rows before it are not the whole
list.

```go
for payment, err := range client.Payments.All(ctx, rail0.ListPaymentsParams{Status: "captured", PerPage: 100}) {
    if err != nil {
        return err
    }
    // … payment …
}
```

**Cursor paging** (`Payments.List`, `Payouts.List`) is the same walk by hand: newest
first, at a constant cost per page, with no total count. Start with `Cursor: true` and an
empty `After`: the request then carries an empty `after`, which is what asks the gateway for
the first cursor page. Then pass each page's `Meta.NextCursor` back as `After` until it comes back
empty (the last page). Without `Cursor` the first page is a numbered one and carries no
`NextCursor`. `NextCursor` is read from the `x-next-cursor` header, or from the `Link` next's
`after` when that header is missing. `Page`, and any `Sort` other than `-created_at`, are
refused beside a cursor (`422 invalid_cursor`). With neither `Cursor` nor `After`, page
numbers work as above.

```go
params := rail0.ListPayoutsParams{PerPage: 100, Cursor: true}
for {
    page, err := client.Payouts.List(ctx, params)
    if err != nil { … }
    // … page.Data …
    if page.Meta.NextCursor == "" {
        break
    }
    params.After = page.Meta.NextCursor
}
```

## Payment methods (public)

Public, buyer-facing discovery of a merchant's accepted payment methods — a
payer that only knows the merchant can list the active wallet/token combinations
it accepts, without holding the merchant's session. Provide **exactly one** of
`AccountID` (all the merchant's active wallets) or `Address` (just that one
wallet); it returns `[]rail0.PaymentMethodWallet` (only active wallets and active
holdings): `Address`, `Label`, `Active` and `Tokens` — no wallet id (a payment names its
payee by address) and no `DeactivatedBy`. No JWT required.

```go
// By merchant account id — all the merchant's active wallets.
methods, _ := client.PaymentMethods.List(ctx, rail0.PaymentMethodsQuery{AccountID: accountID})

// Or by a single wallet address the payer already knows.
methods, _ = client.PaymentMethods.List(ctx, rail0.PaymentMethodsQuery{Address: "0xABC…"})

for _, w := range methods {
    for _, h := range w.Tokens {
        // pay h.Token (h.Token.Symbol on h.Token.ChainID) to w.Address
        fmt.Println(w.Address, h.Token.Symbol, h.Token.ChainID)
    }
}
```

## Payments

The `paymentID` argument to every payment method may be **either** the payment's
UUID **or** its `rail0_id` (the contract's bytes32 id) — the gateway resolves both.

Operation outcomes are happy-path: `void` is allowed only before any capture
(else the contract reverts `AlreadyCaptured`); `release` closes the payment as
`released` on a total release (from `authorized` or `expired`, nothing captured),
as `refunded` when it leaves both balances at zero (the captured part was already
fully refunded, e.g. capture 40 → refund 40 → release 60), and otherwise leaves
the status unchanged; `refund` closes it as `refunded` only once fully
settled, so a partial refund leaves the status unchanged (the `partially_refunded`
value is retained only for historical rows).

```go
// List (requires JWT)
payments, _ := client.Payments.List(ctx, rail0.ListPaymentsParams{
    Status: "authorized",
    Sort:   "-created_at",
})

// Several statuses in one call: matches ANY of them. Sent as one comma-separated
// `status=authorized,expired`; Status and Statuses are unioned if both are set.
open, _ := client.Payments.List(ctx, rail0.ListPaymentsParams{
    Statuses: []string{"authorized", "expired"},
})

// The operator's cross-account list, on the same call: Scope "all" needs an admin
// session (403 otherwise) and unlocks three filters that mean nothing under the
// default "mine" — the payee account, whether a last_error_code is set, and
// authorizations expiring within N seconds (1..90 days).
failing := true
stuck, _ := client.Payments.List(ctx, rail0.ListPaymentsParams{
    Scope:          "all",
    AccountID:      merchantAccountID, // payments whose payee is one of this account's wallets
    HasError:       &failing,
    ExpiringWithin: 24 * 3600,
})

// Every row (list, detail, and the payment embedded in Disputes.List) carries
// InFlight: true while one of its transactions is submitting, submitted, or
// pending with its signed transaction — the balances are about to move, so
// disable further actions on it. No per-row Payments.Get needed.
for _, p := range open.Data {
    if p.InFlight {
        continue // skip in a bulk capture/void
    }
}

// After a submit, wait until nothing is in flight: reads at once, then every 3s for at
// most 300s (rail0.WaitOptions changes both). Settled is not succeeded: a transaction
// that failed settles the payment too, so read Status and LastErrorCode.
payment, err := client.Payments.WaitUntilSettled(ctx, paymentID)
var waitErr *rail0.WaitTimeoutError
if errors.As(err, &waitErr) {
    // Not settled yet. It may still complete: waitErr.Payment is the last one read.
}

// Get (embeds transactions)
p, _ := client.Payments.Get(ctx, rail0ID)

// Update off-chain fields (requires JWT; payer or payee only, any status).
// Returns the updated payment, same shape as Get. nil leaves a field alone, a
// pointer to "" clears it. Description: either party, max 255 characters.
// MerchantNote (the payee's internal note, never shown to the payer) and
// Reference / ReferenceOrigin (the payment's id in the merchant's own system):
// the payee only — 403 not_the_payee for the payer.
desc, empty, ref := "Spring collection", "", "ORD-1042"
p, _ = client.Payments.Update(ctx, rail0ID, rail0.UpdatePaymentRequest{Description: &desc})
p, _ = client.Payments.Update(ctx, rail0ID, rail0.UpdatePaymentRequest{Description: &empty}) // clear
p, _ = client.Payments.Update(ctx, rail0ID, rail0.UpdatePaymentRequest{Reference: &ref})

// Create — optional idempotency key replays the existing payment on retry.
// The key is bound to the request: reusing it with different terms returns
// a 422 with code "idempotency_key_reused", never the first payment.
resp, _ := client.Payments.Create(ctx, rail0.CreatePaymentRequest{
    ChainID: 8453, Mode: "authorize", Amount: "50.00",
    Token: "0x...", Payer: "0x...", Payee: "0x...",
}, "idempotency-key-123")

// Submit payer signature
client.Payments.Sign(ctx, rail0ID, rail0.PayerSignatureRequest{Signature: "0x..."})

// Authorize → Capture (each prepare returns a pending Transaction)
// One of a payment's transactions by id - the lookup for an action id, so a caller
// holding one resolves it directly instead of listing and scanning.
tx0, _ := client.Payments.GetTransaction(ctx, rail0ID, transactionID)

// Idempotent prepare. Without a key, a retry arriving after the first transaction was
// signed and broadcast opens a SECOND one - right for a sequential partial capture,
// wrong for a retry, and only the caller can tell those apart.
tx1, _ := client.Payments.PrepareWithKey(ctx, rail0ID, rail0.OpCapture, orderID,
    rail0.PrepareRequest{Amount: "50.00"})

// The payment record is what every prepared transaction is CHECKED against before
// it is signed (see "Signing"): its chain, RAIL0 contract, rail0_id and token decimals.
payment, _ := client.Payments.Get(ctx, rail0ID)

tx, _ := client.Payments.AuthorizePrepare(ctx, rail0ID)
signedBytes, _ := rail0.SignTransactionFor(tx.UnsignedTransaction, key,
    rail0.TxExpectation{Payment: payment, Operation: "authorize"})
client.Payments.Authorize(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

tx, _ = client.Payments.CapturePrepare(ctx, rail0ID, "50.00")
signedBytes, _ = rail0.SignTransactionFor(tx.UnsignedTransaction, key,
    rail0.TxExpectation{Payment: payment, Operation: "capture", Amount: "50.00"})
client.Payments.Capture(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// Charge: authorize and capture in one step, for a payment created with Mode "charge".
tx, _ = client.Payments.ChargePrepare(ctx, rail0ID)
signedBytes, _ = rail0.SignTransactionFor(tx.UnsignedTransaction, key,
    rail0.TxExpectation{Payment: payment, Operation: "charge"})
client.Payments.Charge(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// Void: cancel an authorization, only while nothing has been captured.
tx, _ = client.Payments.VoidPrepare(ctx, rail0ID)
signedBytes, _ = rail0.SignTransactionFor(tx.UnsignedTransaction, key,
    rail0.TxExpectation{Payment: payment, Operation: "void"})
client.Payments.Void(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// Release: return the uncaptured escrow to the payer once the authorization has expired.
// The payer or the payee may do it; the third argument is the one that signs ("" = the
// signed-in caller).
tx, _ = client.Payments.ReleasePrepare(ctx, rail0ID, "")
signedBytes, _ = rail0.SignTransactionFor(tx.UnsignedTransaction, key,
    rail0.TxExpectation{Payment: payment, Operation: "release"})
client.Payments.Release(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// Refund is two-phase. Phase 1 (omit signature) returns a Transaction whose
// SigningPayload the payee verifies and signs; phase 2 supplies the signature.
ph1, _ := client.Payments.RefundPrepare(ctx, rail0ID, rail0.PrepareRequest{Amount: "10.00"})
want, _ := rail0.PayloadExpectationFor(payment, "10.00")
sig, _ := rail0.SignSigningPayloadFor(ph1.SigningPayload, key, want)
// Phase 2 may also say why (a RefundReason; anything else is 422 unknown_refund_reason)
// and leave the payer a note (at most 255 characters, 422 invalid_refund_note beyond).
// Both are off-chain, not signed, visible to both parties, and read back on the refund
// transaction as RefundReason, RefundReasonDescription and RefundNote.
ph2, _ := client.Payments.RefundPrepare(ctx, rail0ID, rail0.PrepareRequest{
    Amount: "10.00", Signature: rail0.PackSignature(sig),
    Reason: rail0.RefundReasonReturned, Note: "Refunded on return of the goods",
})
signedBytes, _ = rail0.SignTransactionFor(ph2.UnsignedTransaction, key,
    rail0.TxExpectation{Payment: payment, Operation: "refund", Amount: "10.00"})
client.Payments.Refund(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// Generic op helpers also exist:
client.Payments.Prepare(ctx, rail0ID, rail0.OpVoid)
client.Payments.Submit(ctx, rail0ID, rail0.OpVoid, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// MetaMask (and any wallet that signs + broadcasts in one step) reports the
// broadcast tx hash instead of a raw signed transaction. Record it with
// SubmitByHash (POST /payments/{id}/{op}/submitted). Payee-only for the merchant
// operations; `release` accepts either the payer or payee.
client.Payments.SubmitByHash(ctx, rail0ID, rail0.OpCapture, rail0.SubmitByHashRequest{TransactionHash: "0x..."})

// Transactions for a payment
// Sort accepts created_at, updated_at, block_number, confirmed_at (any other field is a 422).
txs, _ := client.Payments.Transactions(ctx, rail0ID, rail0.ListTransactionsParams{Sort: "-confirmed_at"})
// Statuses works here too: what is on its way to the chain, in one call.
moving, _ := client.Payments.Transactions(ctx, rail0ID, rail0.ListTransactionsParams{
    Statuses: []string{"submitting", "submitted"},
})

// Redrive a broadcast that was prepared and signed but never landed. Offer this on
// Transaction.Redrivable — the same predicate the gateway guards the route with — and
// not on `status == "pending"`: a pending row holding no signed transaction is not
// redrivable, and there the next step is submitting the signature. Payee-gated, or
// an operator session on any payment (audited as transaction.redrive).
tx, _ := client.Payments.Redrive(ctx, rail0ID, "019f8a3d-…")
```

### Disputes

> **Operations go through the gateway.** The gateway mirrors only the operations it prepared. A dispute, close-dispute, capture, void, refund or release sent to the RAIL0 contract directly — outside this SDK's prepare/submit calls — happens on-chain, but the payment's status and balances on the gateway do not change and no webhook is sent; a merchant is not told about a dispute its buyer opened that way. The gateway records it for its operators as a sync error (`external_operation`).

Disputes are payer-driven and signal-only (they never move funds). They follow
the same prepare → submit lifecycle as the other operations: prepare returns a
pending `Transaction` with the unsigned tx, the payer signs it, and Submit
broadcasts the signed raw tx. The on-chain event then flips the payment's
`Disputed` flag.

```go
// Open a dispute (payer only). reason is optional: a DisputeOpenReason code, or
// exactly that code's bytes32 as rail0.DisputeReason("0x…"). Omit it to open the
// dispute with no reason: client.Payments.DisputePrepare(ctx, rail0ID).
tx, _ := client.Payments.DisputePrepare(ctx, rail0ID, rail0.DisputeOpenReasonNotReceived)
signedBytes, _ := rail0.SignTransactionFor(tx.UnsignedTransaction, payerKey,
    rail0.TxExpectation{Payment: payment, Operation: "dispute"})
client.Payments.Dispute(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// Close a dispute (payer only), optionally with a reason from the CLOSE list
tx, _ = client.Payments.CloseDisputePrepare(ctx, rail0ID, rail0.DisputeCloseReasonWithdrawn)
client.Payments.CloseDispute(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: signedBytes})

// MetaMask buyer: report the broadcast dispute / close-dispute tx by hash instead
// of a raw signed tx (payer-only; the payer authenticates account-less via SIWE).
client.Payments.DisputeSubmitByHash(ctx, rail0ID, rail0.SubmitByHashRequest{TransactionHash: "0x..."})
client.Payments.CloseDisputeSubmitByHash(ctx, rail0ID, rail0.SubmitByHashRequest{TransactionHash: "0x..."})

// Open/close history for a payment
disputes, _ := client.Payments.Disputes(ctx, rail0ID)

// Account-level: every dispute (open AND closed) across the caller's payments,
// each with its parent payment embedded. Unlike the `disputed` flag on
// Payments.List (current-state), this still surfaces closed disputes.
all, _ := client.Disputes.List(ctx, rail0.ListDisputesParams{Status: "closed"})
for _, d := range all.Data {
    _ = d.Payment.Rail0Id // embedded payment
}
```

`DisputePrepareWithKey` and `CloseDisputePrepareWithKey` take an idempotency key, as
`PrepareWithKey` does for the other operations. The whole flow is in
[`examples/05-dispute`](examples/05-dispute/main.go).

#### Dispute reasons

The reason is a code from the gateway's dispute-reason dictionary; on-chain it is
the bytes32 `keccak256("rail0.dispute.<code>")`. There are two lists — a dispute is
opened with one and closed with the other — plus a system close reason the protocol
records on its own:

| List | Codes |
| --- | --- |
| `rail0.DisputeOpenReasons` | `not_received`, `not_as_described`, `damaged_or_defective`, `duplicate`, `incorrect_amount`, `cancelled`, `refund_not_received`, `unauthorized`, `other` |
| `rail0.DisputeCloseReasons` | `resolved_with_merchant`, `withdrawn`, `item_received`, `other` |
| `rail0.DisputeSystemCloseReasons` | `full_refund` (a full refund auto-closed the dispute — never sent by a caller) |

Each entry is a `DisputeReasonInfo{Code, Description, Bytes32}`, and every code has a
typed constant (`rail0.DisputeOpenReasonNotReceived`, `rail0.DisputeCloseReasonOther`,
…). The reason is optional on both prepares: omit it (or pass `""`) and the SDK
leaves `reason` out of the request; the gateway then puts the zero bytes32 in the
calldata (it treats an explicit all-zero bytes32 the same way). A supplied value
outside the right list is refused by the gateway with HTTP 422
`unknown_dispute_reason`. Validate user input before the call with the same rule the
gateway applies:

```go
var reasons []rail0.DisputeReason // empty = no reason
if input != "" {
    info, ok := rail0.LookupDisputeOpenReason(input) // code or bytes32 (any hex case)
    if !ok {
        // not a code you can open a dispute with — offer rail0.DisputeOpenReasons
    }
    reasons = append(reasons, info.Code)
}
tx, _ := client.Payments.DisputePrepare(ctx, rail0ID, reasons...)
```

A `Dispute` reads its reasons back as `ReasonCode`/`ReasonDescription` and
`CloseReasonCode`/`CloseReasonDescription` next to the raw bytes32 `Reason` and
`CloseReason`. A dispute opened or closed with no reason (the zero bytes32) has an
empty code and the description `"No reason given"`; a non-zero bytes32 outside the
dictionary (a direct contract call) keeps its raw value with an empty code and the
description `"Unrecognised reason"`.

## Account (JWT)

```go
// The caller's OWN profile. The gateway's /accounts/{id} is behind an ownership
// guard (a JWT whose account matches the path), so there is no way to read
// another merchant's account here — and an id that is not an account answers 404
// exactly as another account's id does, so the pair says nothing about existence.
me, _ := client.Accounts.Get(ctx, accountID)
fmt.Println(me.Name, me.Email, me.PriorityTip)

// Change the display name and/or contact email. Every field optional, at least one
// required (an empty request is a 400 validation_failed); unset fields stay off the wire.
me, err := client.Accounts.Update(ctx, accountID, rail0.UpdateAccountRequest{
    Email: "ops@example.com",
})

// PriorityTip is the fee setting of the account's OWN transactions (authorize, capture,
// void, release, refund): true, the default, tips the network's suggested priority fee;
// false uses the chain's minimum tip (0 on most chains, 25 gwei on Polygon PoS/Amoy).
// A pointer, so that false is a value and nil leaves it alone.
off := false
me, err = client.Accounts.Update(ctx, accountID, rail0.UpdateAccountRequest{PriorityTip: &off})

// The payment windows of the account's NEW payments: a number of seconds, or back to the
// gateway default (sent as null); nil leaves a window alone. me.PaymentWindows says which
// are the account's own and the bounds (422 invalid_payment_windows outside them).
me, err = client.Accounts.Update(ctx, accountID, rail0.UpdateAccountRequest{
    AuthorizationTTL: rail0.WindowSeconds(2 * 86400),
    RefundTTL:        rail0.WindowDefault(),
})

// Email notifications: the events emailed to the account's contact address, as webhook
// topics. Only exceptions are emailed; me.EmailNotificationOptions lists what can be
// chosen (Available), the default set, and whether the account chose (Custom).
// EmailTopics(...) sets the list, EmailTopics() with none turns the mail off (sent as
// []), EmailNotificationsDefault() goes back to the default set (sent as null); nil
// leaves it alone. A topic outside Available is 422 invalid_email_notifications.
me, err = client.Accounts.Update(ctx, accountID, rail0.UpdateAccountRequest{
    EmailNotifications: rail0.EmailTopics("payments.disputed", "payouts.failed"),
})
```

`Update` edits only the holder's own profile. Name and email are each unique across
accounts, so one already taken answers `409` (`conflict`). A deactivated account or
signed-in wallet answers `403` `account_deactivated` / `wallet_deactivated`. The
account's `active` flag is an operator action, on [`client.Admin`](#accounts-and-wallets), not here; `priority_tip`
is the owner's (or an admin's) and never touches the buyer's dispute/close_dispute gas.

## Operator (admin)

`client.Admin` is the operator's side of the gateway: the cross-account routes under
`/admin`. It needs a session whose account holds the operator grant (`auth.Admin` is
true after `Auth.Login`); any other session is answered `403` `forbidden`. The SDK
otherwise tracks the public surface, and this is the deliberate exception: what an
operator does from a terminal.

```go
// One verdict, then a named check per thing that can be wrong. Always 200: a degraded
// system is the content, so read h.Status ("ok", "degraded", "error"), not err.
h, _ := client.Admin.Health(ctx)
rpc, _ := client.Admin.RPCHealth(ctx) // every active chain's endpoints, probed from the gateway

// Transactions across every account, or only the stuck ones.
stuck, _ := client.Admin.Transactions(ctx, rail0.ListAdminTransactionsParams{Stuck: "any"})
one, _ := client.Admin.Transactions(ctx, rail0.ListAdminTransactionsParams{Hash: "0x…"})
for _, tx := range stuck.Data {
    fmt.Println(tx.ID, tx.Operation, tx.Status, tx.ErrorReason, tx.Payment.Rail0ID)
}

// Why an indexer callback could not be applied.
errs, _ := client.Admin.SyncErrors(ctx, rail0.ListSyncErrorsParams{
    SyncErrorFilter: rail0.SyncErrorFilter{Reason: "not_found"},
})

// One payment across accounts: its deliveries, its disputes, what operators did to it.
deliveries, _ := client.Admin.EventCallbacks(ctx, rail0.ListAdminEventCallbacksParams{PaymentID: paymentID})
disputes, _ := client.Admin.Disputes(ctx, rail0.ListAdminDisputesParams{PaymentID: paymentID})
actions, _ := client.Admin.Actions(ctx, rail0.ListAdminActionsParams{PaymentID: paymentUUID}) // UUID only

// Webhook subscriptions across accounts: which circuits are open, and closing one.
open, _ := client.Admin.Webhooks(ctx, rail0.ListAdminWebhooksParams{CircuitState: "open"})
for _, wh := range open.Data {
    fmt.Println(wh.ID, wh.AccountID, wh.CallbackURL, wh.CircuitFailureCount, wh.LastAttemptStatus)
}
failed, _ := client.Admin.EventCallbacks(ctx, rail0.ListAdminEventCallbacksParams{WebhookID: webhookID, Status: "failed"})
_, err := client.Admin.ResetWebhookCircuit(ctx, webhookID) // a write: write mode, audited

// The audit log: every operator write, who did it and to whom.
log, _ := client.Admin.Actions(ctx, rail0.ListAdminActionsParams{TargetAccountID: accountID, From: "2026-11-01T00:00:00Z"})
```

Every list is paged like the others (`Meta`, `Sort`, `Page`, `PerPage`).

### Accounts and wallets

```go
// Find an account: a part of the name or email, a wallet address or its beginning, or the id.
found, _ := client.Admin.Accounts(ctx, rail0.ListAdminAccountsParams{Query: "0x2d2b…"})
account, _ := client.Admin.Account(ctx, accountID) // the whole record: Active, Status, Admin

// What a deactivation would leave in motion: payments in flight, escrow, open disputes, payouts.
exposure, _ := client.Admin.AccountExposure(ctx, accountID)
if !exposure.Empty {
    for _, t := range exposure.Payments.ByToken {
        fmt.Println(t.Symbol, t.AmountFormatted, "in", t.Count, "payments")
    }
}

// Writes: in write mode (below), audited.
_, err := client.Admin.DeactivateAccount(ctx, accountID, false) // 409 account_has_open_exposure while it has any
_, err = client.Admin.DeactivateAccount(ctx, accountID, true)   // the operator read the figures and decided
_, err = client.Admin.ActivateAccount(ctx, accountID)

// A wallet: what still names its address, then the switch.
usage, _ := client.Admin.WalletUsage(ctx, accountID, walletIDOrAddress)
wallets, _ := client.Wallets.List(ctx, accountID) // any account, for an operator
off := false
_, err = client.Wallets.Update(ctx, accountID, walletID, rail0.UpdateWalletRequest{Active: &off}) // write mode
```

- A deactivated account can start no new payment and write no payout. What is already in
  motion stays where it is, and nothing is lost: escrow returns to the buyer by void or
  release, and the wallet is the merchant's.
- The gateway also refuses an operator's own account (`422` `self_deactivate`) and the
  account holding the last active operator grant (`422` `last_admin`).
- The wallet list and the wallet switch are the public `client.Wallets` calls: the gateway
  widens them for an operator session. A wallet an operator switched off can be switched
  back on only by an operator; the account's only active wallet cannot be switched off
  (`422` `last_active_wallet`).

### Onboarding requests

A merchant's account is born when the merchant claims an onboarding request, by signing
with the wallet the request names, from the link in the email. The operator creates the
request (an invite) and follows it. **No answer carries the link**: it exists only in the
email, and every new one makes the previous stop working.

```go
// Open and expired by default: the requests still waiting for something.
failed := true
reqs, _ := client.Admin.Onboardings(ctx, rail0.ListOnboardingsParams{SendFailed: &failed})
for _, r := range reqs.Data {
    fmt.Println(r.ID, r.Email, r.Status, r.LastSendError, r.Conflicts)
}

// Writes: in write mode (below), audited.
out, err := client.Admin.Invite(ctx, rail0.InviteRequest{Name: "Acme", Email: "ops@acme.example", Address: "0x…"})
out, err = client.Admin.CorrectOnboarding(ctx, id, rail0.CorrectOnboardingRequest{Email: "right@acme.example"})
sent, err := client.Admin.ResendOnboarding(ctx, id) // also how a failed send is retried
err = client.Admin.CancelOnboarding(ctx, id)        // a completed request is history: 422 onboarding_completed
```

- `Invite` posts to `/signup`, the public sign-up's route: the token is what makes it an
  invite. On a client that carries none it returns `rail0.ErrInviteNeedsSession` and sends
  nothing.
- A name, email or address an account already holds answers `409` (`account_name_taken`,
  `account_email_taken`, `account_wallet_taken`); an email the environment may not write
  to, `422` `email_domain_not_allowed`.

### The operator role

The role is a grant beside the account: who vouched for it, why, and optionally until
when.

```go
grants, _ := client.Admin.Operators(ctx) // every grant, expired ones included, with account and grantor
for _, g := range grants {
    fmt.Println(g.AccountID, g.Note, g.ExpiresAt, g.GrantedBy)
}

// Writes: in write mode (below), audited.
g, err := client.Admin.GrantOperator(ctx, accountID, rail0.GrantOperatorRequest{
    Note:      "on call this week",
    ExpiresAt: "2026-12-03T00:00:00Z", // optional: past it the grant opens nothing
})
err = client.Admin.RevokeOperator(ctx, accountID) // the ACCOUNT's id, not the grant's
```

- From its next request the account reads every account and, in write mode, writes to
  them: grant it to people, with a note, and time-box it when the need is temporary.
- An account that already holds a grant, expired or not, answers `409` `conflict`: revoke
  it first to change its note or expiry. An expiry not in the future, `422`
  `expiry_in_the_past`.
- An operator cannot revoke their own grant (`422` `self_revoke`) and the last active
  operator cannot be revoked (`422` `last_admin`).

### Configuration and the chain catalogue

```go
// What the gateway is running with: every window, threshold, limit and feature flag.
cfg, _ := client.Admin.Config(ctx) // group → setting → {value, env, overridden, description}
enabled := cfg["payouts"].(map[string]any)["enabled"].(map[string]any)
fmt.Println(enabled["value"], enabled["env"], enabled["overridden"])

// What it is configured to serve, what is not in service included (whole rows).
chains, _ := client.Admin.Blockchains(ctx)
tokens, _ := client.Admin.Tokens(ctx)
contracts, _ := client.Admin.Contracts(ctx)

// The catalogue is served from memory: what a reload would change, then the reload.
diff, _ := client.Admin.CatalogDiff(ctx) // diff.Stale, diff.Pending, added / removed / changed
r, err := client.Admin.ReloadCatalog(ctx) // a write: write mode, audited
```

- These come back as the gateway sends them (maps): whole-record views and a table of
  settings gain entries with a gateway release, and nothing is dropped on the way.
- No secret is in them. A keyed RPC endpoint appears as its template, with a
  `{RAIL0_RPC_KEY_<NAME>}` placeholder.
- `CatalogDiff` and `ReloadCatalog` are about **one process**, the one that answers. Where
  several serve (web machines, a worker) a restart is what reaches them all.

### Payouts, read-only

```go
payouts, _ := client.Admin.Payouts(ctx, rail0.ListAdminPayoutsParams{Statuses: []string{"failed"}})
one, _ := client.Admin.Payout(ctx, payoutID)
trail, _ := client.Admin.PayoutEvents(ctx, payoutID)

dests, _ := client.Admin.PayoutDestinations(ctx, rail0.ListAdminPayoutDestinationsParams{AccountID: accountID})
dest, _ := client.Admin.PayoutDestination(ctx, destinationID)
events, _ := client.Admin.PayoutDestinationEvents(ctx, destinationID)
```

An operator can look, not act: the gateway is non-custodial and every payout write is the
destination wallet's own. With the payouts feature off on the gateway these routes answer
`404`.

### Write mode

An operator session **reads**. A request that writes is refused `403`
`write_mode_required` until the client carries a write-mode token: a second JWT for the
same session, valid one hour by default and never longer than the session. No signature
is asked; both switches are audited on the gateway.

```go
wm, err := client.Admin.EnableWriteMode(ctx) // POST /admin/write_mode
client.SetToken(wm.Token)                    // write from here on, until wm.ExpiresAt

// Clears exactly the rows the same filter lists, and returns how many went.
deleted, err := client.Admin.ClearSyncErrors(ctx, rail0.SyncErrorFilter{Reason: "not_found"})

revoked, _ := client.Admin.DisableWriteMode(ctx) // revokes the write-mode token presented
client.SetToken(sessionToken)                    // back to reading
```

- The SDK never swaps the tokens by itself: when a client may write is the caller's
  decision. The write-mode token is a credential like the session's: do not log it.
- `ClearSyncErrors` with an **empty filter empties the ledger**, `balance_divergence`
  rows included, and `Health` reports their standing count: filter by `Reason` to drop a
  backlog and keep the divergences.
- `client.Admin.WriteMode(ctx)` says whether the token the client carries is in write
  mode, and until when.

## Payouts (JWT)

A payout moves tokens from a merchant wallet to a deposit address at a venue of the
merchant's own — an exchange account, Circle Mint, another wallet they control — where
they turn it into fiat. The gateway does the on-chain leg and nothing else: it builds
an unsigned ERC-20 `transfer(address,uint256)` from the wallet to a registered
**destination**, and the merchant's key signs it. It never holds funds or keys and never
talks to the venue.

### 1. Register a destination — with the merchant's confirmation

A destination is bound to **one chain and one token**: an EVM address is the same string
on every chain, but a venue credits only the network it issued the address for. Create
it with the address generated at the venue **with the network set to that chain**.

The gateway refuses the request (`422 confirmation_required`) unless `ConfirmDetails`
is `true`, and the SDK never sets it for you: it is the merchant's statement, recorded
in the destination's audit trail, that they checked the details. Show them
`rail0.PayoutDetailsConfirmationText` (version `details_v1`) and set it only on their
explicit agreement:

> I have checked the address, network, token and minimum deposit on the venue's deposit
> page and confirm they are correct. Funds sent to a wrong address or network, or below
> the venue's minimum, may be permanently lost and cannot be recovered by rail0.

```go
minAmount := rail0.Uint256String("11000000") // from the venue's deposit page
dest, err := client.PayoutDestinations.Create(ctx, rail0.CreatePayoutDestinationRequest{
    WalletID:       walletID,              // the session's own wallet (uuid or address)
    ChainID:        5042002,               // the network the venue issued the address for
    Token:          "0x3600000000000000000000000000000000000000",
    Address:        "0x…",                 // the venue's deposit address
    Label:          "Kraken EUR",          // required, unique within the account
    MinAmount:      &minAmount,            // the venue's deposit minimum, base units — or NoMinimum: true
    ConfirmDetails: merchantConfirmed,     // true only after the merchant accepted the text above
})
// dest.Status == "unverified"
```

Every destination has a **name**: `Label` is required and unique within the account
(compared ignoring case, after trimming). A blank one returns `rail0.ErrPayoutLabelRequired`
before any request (gateway `422 label_required`); a label another live destination of the
account already has is `409 payout_destination_label_taken`. Deleting a destination frees
its label.

The venue's minimum deposit is a **required answer**: either `MinAmount` (base units, read
from its deposit page; `"0"` is a figure like any other) or `NoMinimum: true` when the
venue has none — exactly one, and the SDK never picks for you. `Create` checks it before
any request: neither, or a `MinAmount` pointing to `""`, returns
`rail0.ErrPayoutMinimumRequired` (gateway `422 minimum_required`); both returns
`rail0.ErrPayoutMinimumConflict` (`422 minimum_conflict`). The destination reports it as
`MinAmount` / `NoMinimum`; both empty means a destination registered before the minimum
was asked, which still works and can be completed with `Update`.

A venue minimum is a small figure, so the gateway caps it: `MinAmount` may be at most
**100 units of the token** (`100000000` base units for a 6-decimal stablecoin), on `Create`
and on `Update`. Above it the answer is `422 minimum_too_high`, and the detail names the
ceiling in the token (`min_amount may be at most 100 USDC for a payout destination.`).
The ceiling keeps the proof transfer small, since the proof is raised to the minimum.

### 2. Prove the address, then confirm it

Until it is verified a destination takes the **proof** amount at most
(`payout_destination_unverified`). The proof is 1 token unit by default, raised to the
destination's minimum when that is higher. Once it is mined and the venue shows it
credited, the merchant confirms — the one fact the gateway cannot see:

```go
proof, err := client.Payouts.PrepareAndSubmit(ctx, rail0.PreparePayoutRequest{
    DestinationID: dest.ID,
    Purpose:       rail0.PayoutPurposeProof,
}, key)
// …wait for proof.Status == "confirmed" (Payouts.Get, or the payouts.confirmed webhook)
// and for the venue to credit it, then:
dest, err = client.PayoutDestinations.Confirm(ctx, dest.ID) // now "verified"
```

### 3. Pay out: prepare → verify → sign → submit

`Amount` is a human decimal (`"125.50"`), or `rail0.PayoutAmountAll` for the wallet's
balance minus the **reserves kept back**. They are decided at payout time, and both are
kept by default:

- the **refund reserve** — the refundable balance of the wallet's payments in this token
  still inside their refund window (a refund pulls from the payee wallet, so an emptied
  wallet fails its next refund);
- the **gas reserve** — only on a chain whose gas is paid in this very token (Arc's USDC):
  the gas for those refunds and for the captures the wallet still owes. On such a chain
  the transfer's own gas allowance is kept back too.

`KeepRefundReserve` / `KeepGasReserve` set to `false` opt out of one for this payout only
— a later refund (or, without the gas reserve, a later capture) may then fail for lack of
funds. The payout records what it kept back (`RefundReserve`, `GasReserve`).
`PayoutDestinations.Reserves` shows the figures beforehand, with `Available` = what
`PayoutAmountAll` moves with both kept. A payout below the destination's `MinAmount` is
refused (`payout_below_minimum`), at prepare and again at submit.

```go
r, _ := client.PayoutDestinations.Reserves(ctx, dest.ID)
fmt.Println(r.BalanceFormatted, r.RefundReserveFormatted, r.GasReserveFormatted, r.AvailableFormatted)

// Move everything except the gas reserve, keeping nothing back for refunds.
no := false
payout, err := client.Payouts.PrepareAndSubmit(ctx, rail0.PreparePayoutRequest{
    DestinationID:     dest.ID,
    Amount:            rail0.PayoutAmountAll,
    KeepRefundReserve: &no,
}, key)
```

```go
// One call: prepare, verify the transfer, sign it with the key, submit (the gateway broadcasts).
payout, err := client.Payouts.PrepareAndSubmit(ctx, rail0.PreparePayoutRequest{
    DestinationID: dest.ID,
    Amount:        "125.50",
}, key)
```

Step by step — the same checks, for a signer that is not a local key or a wallet that
broadcasts itself:

```go
payout, _ := client.Payouts.Prepare(ctx, rail0.PreparePayoutRequest{DestinationID: dest.ID, Amount: "125.50"})
dest, _ := client.PayoutDestinations.Get(ctx, payout.DestinationID) // read it yourself
want := rail0.PayoutTransferExpectationFor(dest, payout.Amount)    // or your own base units

// Offline signing: verify + sign, then the gateway broadcasts.
raw, err := rail0.SignPayoutTransfer(payout.UnsignedTransaction, key, want)
payout, err = client.Payouts.Submit(ctx, payout.ID, raw)

// Or: verify, sign and broadcast with your own wallet, then report the hash.
if err := rail0.VerifyPayoutTransfer(payout.UnsignedTransaction, walletAddress, want); err != nil { … }
payout, err = client.Payouts.Submitted(ctx, payout.ID, txHash)
```

**What `VerifyPayoutTransfer` checks.** The payout's `unsigned_transaction` is not a RAIL0
call but a plain ERC-20 transfer, so signed blindly it could send the wallet's balance
anywhere. Before the key touches it, the transaction must be **exactly**: value 0;
`chain_id` = the destination's chain; `from` (when present) = the signing key; `to` = the
token contract; calldata = `0xa9059cbb` + the destination address (a clean left-padded
word) + the amount — 68 bytes, nothing trailing. Every expectation field is required
(fail-closed). `SignAndSubmit` / `PrepareAndSubmit` read the destination **again** rather
than trusting the prepare response, and `PrepareAndSubmit` also holds a decimal `Amount`
to the base units it scales from the public token catalog. A refusal is an error starting
`rail0: refusing to sign:` and no signature exists. `MaxFeeWei`, on the expectation or on
the request given to `PrepareAndSubmit`, also [caps the network fee](#capping-the-network-fee).

### After the submit

- **A submit that fails may still have sent the transfer** (a timeout, a cut connection, a
  `5xx`). `SignAndSubmit` / `PrepareAndSubmit` then return a `*rail0.PayoutSubmitError`
  whose `PayoutID` is what to look at with `client.Payouts.Get` **before** sending again:
  calling `PrepareAndSubmit` again once the first transfer is confirmed pays twice.
- `client.Payouts.WaitUntilSettled(ctx, id)` reads the payout until it is `confirmed` or
  `failed` and returns it, on the same terms as `Payments.WaitUntilSettled`.
- While a transfer from the same wallet in the same token is on its way, every prepare is
  refused with `409 payout_in_progress`; the error's `Body` names that payout in
  `payout_id`. Prepare again once it is settled.
- A node refusal is a `502` (`insufficient_gas_funds`, …): the payout stays `pending`
  but **signed** — `client.Payouts.Resend(ctx, id)` re-broadcasts the same bytes (same
  nonce, so it can be mined once at most). A signed payout cannot be re-prepared or
  cancelled (`payout_already_signed`).
- `client.Payouts.Cancel(ctx, id)` fails an unsigned pending payout (`error_code`
  `cancelled`), freeing the destination for a new prepare.
- A wallet that sped up or replaced its transaction reports the new hash with
  `Submitted`, even after the payout failed `submission_timeout` or `dropped`.
- One pending payout per destination; at most 10 payouts per wallet per hour
  (`payout_limit_reached`).

### Editing a destination, lists and audit trail

```go
// A new label is never blank (ErrPayoutLabelRequired, before any request) and unique
// within the account (409 payout_destination_label_taken).
label := "Kraken EUR (main)"
dest, _ = client.PayoutDestinations.Update(ctx, dest.ID, rail0.UpdatePayoutDestinationRequest{Label: &label})

// Changing the minimum needs the same confirmation; raising it above the latest proof
// takes the verification away (send a new proof at the new minimum). NoMinimum: true
// removes the minimum; "" is refused (ErrPayoutMinimumRequired), and MinAmount together
// with NoMinimum is ErrPayoutMinimumConflict, both before any request.
minimum := rail0.Uint256String("15000000")
dest, _ = client.PayoutDestinations.Update(ctx, dest.ID, rail0.UpdatePayoutDestinationRequest{
    MinAmount: &minimum, ConfirmDetails: merchantConfirmed,
})

off := false // any wallet of the account may disable; only the destination's own re-enables
dest, _ = client.PayoutDestinations.Update(ctx, dest.ID, rail0.UpdatePayoutDestinationRequest{Active: &off})

// Soft delete (only the destination's own wallet): it leaves the lists and frees its
// payment method (one destination per token and chain) for another address and its
// label for another destination; Get and Events still read it, with DeletedAt set and Status "disabled". A
// signed pending payout refuses it (409 payout_already_signed).
dest, _ = client.PayoutDestinations.Delete(ctx, dest.ID)

dests, _ := client.PayoutDestinations.List(ctx, rail0.ListPayoutDestinationsParams{Status: "verified"})
all, _ := client.PayoutDestinations.List(ctx, rail0.ListPayoutDestinationsParams{IncludeDeleted: true})
page, _ := client.Payouts.List(ctx, rail0.ListPayoutsParams{
    DestinationID: dest.ID,
    Statuses:      []string{rail0.PayoutStatusPending, rail0.PayoutStatusSubmitted},
})
events, _ := client.PayoutDestinations.Events(ctx, dest.ID) // the destination's and its payouts', newest first
events, _ = client.Payouts.Events(ctx, payout.ID)
```

A runnable walk-through of the whole flow (confirmation prompt, proof, confirm,
`PrepareAndSubmit`, polling to `confirmed`) is in
[`examples/04-payout`](examples/04-payout/main.go).

Lists page like `Payments.List`, by page number or by cursor (see [Pagination](#pagination)). A deactivated account
is read-only for payouts: every write is `403 account_deactivated`. Webhooks:
`rail0.TopicPayoutsConfirmed`, `rail0.TopicPayoutsFailed` (every failure; `error_code`
says which) and `rail0.TopicPayoutDestinationsVerified`.

## Analytics (JWT + account)

Merchant sales analytics, scoped to the authenticated **account**'s own wallets as
payee — a merchant only ever sees its own sales. Every endpoint needs a JWT bound to
a non-null account (401 without a token, 403 for an account-less buyer session).
Reads are aggregates (counts / SUMs), not payment records.

Every call takes the optional `Payee` filter to narrow the rollups to **one** of the
account's wallets instead of all of them. It must be a 0x address the account owns: the
gateway answers 403 for any other wallet and 400 for a malformed address. Leave it empty
for the whole account.

Amounts are token base-unit integer strings and are only summed **within** a single
`(token, chain)` — different tokens are never added together, so per-token volume
comes with its `Decimals` for display.

```go
// Headline KPIs: order/dispute counts, refund/dispute/failed rates, by-status counts,
// per-(token, chain) volume and per-chain gas. All filters optional.
sum, _ := client.Analytics.Summary(ctx, rail0.AnalyticsFilters{
    Mode: "charge", From: "2026-01-01T00:00:00Z", To: "2026-02-01T00:00:00Z",
})
fmt.Println(sum.Orders, sum.RefundRate, sum.ByStatus["captured"])

// The same KPIs for just one of the account's wallets (403 if the account does not own it).
one, _ := client.Analytics.Summary(ctx, rail0.AnalyticsFilters{Payee: "0x…"})
fmt.Println(one.Orders)
for _, v := range sum.Volume {
    // Settled/Escrowed say where the money is now (mirrored on-chain residuals);
    // Captured/Refunded say what happened (confirmed transactions).
    fmt.Println(v.Symbol, v.Gross, v.Settled, v.Captured) // format with *v.Decimals
}

// Gas the merchant's own transactions cost, per CHAIN and in that chain's NATIVE
// token — never summed across chains, since Base ETH and Polygon POL are different
// currencies. Wasted is gas an on-chain revert burned.
for _, g := range sum.Gas {
    fmt.Println(*g.ChainName, g.Spent, g.Wasted, *g.Symbol) // Decimals is always 18
    // Mean broadcast→confirmation for that chain; nil when none confirmed (not 0, which
    // would read as instant).
    if g.ConfirmationSecs != nil {
        fmt.Println("confirms in", *g.ConfirmationSecs, "s")
    }
}

// Why the failures failed, commonest first. FailedRate says how much fails; this says
// what to act on — a revert is a state problem, a rejection that never reached the chain
// is a wallet problem.
for _, f := range sum.Failures {
    fmt.Println(f.Code, f.Transactions)
}

// The same gas regrouped: by payment status, and by the operation that paid it.
// Each cut adds back up to its chain's row. Orders is the denominator for the
// average cost of an order, and is nil on the by-operation cut — one order spans
// several operations. FailedRate is per resolved TRANSACTION, not per order.
for _, s := range sum.GasByStatus {
    fmt.Println(s.Key, s.Spent, s.Orders) // e.g. "captured" 62000 2
}

// Order count per time bucket (oldest first). Per-bucket Volume is non-nil only
// when BOTH Token and ChainID are set (a single token is summable). Interval is
// "day" (default), "week", or "month".
buckets, _ := client.Analytics.Timeseries(ctx, rail0.TimeseriesParams{
    AnalyticsFilters: rail0.AnalyticsFilters{Token: "0x…", ChainID: 8453},
    Interval:         "week",
})

// Aggregate orders by a dimension (By is required): "token" | "chain" | "mode" |
// "status" | "operation". token/chain rows carry Token/ChainID/Decimals/Volume;
// mode/status rows are counts only (those fields are nil). Row.Key is the dimension
// value.
rows, _ := client.Analytics.Breakdown(ctx, rail0.BreakdownParams{By: "token"})
for _, r := range rows {
    fmt.Println(r.Key, r.Orders) // r.Key is a string (or an int chain id fallback)
}

// "operation" is the one dimension that groups the merchant's own CONFIRMED
// transactions rather than payments, so it reports both counts: Transactions is how
// often the operation ran — a partial capture runs several times on one order — and
// Orders is how many orders it touched.
ops, _ := client.Analytics.Breakdown(ctx, rail0.BreakdownParams{By: "operation"})
for _, r := range ops {
    fmt.Println(r.Key, *r.Transactions, r.Orders) // e.g. capture 2 1
}
```

## Signing

The SDK signs locally — the gateway never holds a private key. Two kinds of
signature are needed across the lifecycle:

- **EIP-3009 authorization** (off-chain), stored via `Payments.Sign` / supplied to
  `RefundPrepare` phase-2.
- **EIP-1559 transaction** signing for each `prepare`→`submit` step.

```go
key, _ := rail0.HexToPrivateKey("0x…") // 0x-hex → 32 raw bytes

// EIP-1559: verify, then sign a prepare step's unsigned_transaction → raw hex for
// submit. The expectation is the payment record you already hold, the operation you
// prepared, and (capture/refund only) the human amount you passed to the prepare.
payment, _ := client.Payments.Get(ctx, rail0ID)
raw, err := rail0.SignTransactionFor(tx.UnsignedTransaction, key,
    rail0.TxExpectation{Payment: payment, Operation: "authorize"})
if err != nil { /* "rail0: refusing to sign: …" — nothing was signed */ }
client.Payments.Authorize(ctx, rail0ID, rail0.SubmitTransactionRequest{SignedTransaction: raw})

// EIP-3009 authorization: verify, then sign the gateway's signing_payload VERBATIM.
// One call for every operation — authorize, charge, refund — because which typehash
// and which fields to use is stated by the payload itself.
//
// Create: build the expectation from the REQUEST you sent, not from the response
// being checked. Value is your human amount scaled by the token's decimals (from
// Tokens.List, or the registry, e.g. 6 for USDC).
req := rail0.CreatePaymentRequest{ChainID: 8453, Mode: "authorize", Amount: "50.00",
    Token: usdc, Payer: buyer, Payee: merchant}
units, _ := rail0.ToBaseUnits(req.Amount, 6) // "50000000"
created, _ := client.Payments.Create(ctx, req)
sig, err := rail0.SignSigningPayloadFor(created.SigningPayload, key, rail0.PayloadExpectation{
    ChainID: req.ChainID, Token: req.Token, To: created.Rail0Contract, Value: units,
})
if err != nil { /* "rail0: refusing to sign: …" — nothing was signed */ }
packed := rail0.PackSignature(sig) // 0x + r || s || v, what the gateway expects
client.Payments.Sign(ctx, created.Rail0Id, rail0.PayerSignatureRequest{Signature: packed})

// Re-signing a payment that is still unsigned: the payment record is what the payer
// agrees to, so its stored amount is the expectation ("" = Payment.Amount).
payment, _ = client.Payments.Get(ctx, rail0ID)
want, _ := rail0.PayloadExpectationFor(payment, "")
sig, err = rail0.SignSigningPayloadFor(payment.SigningPayload, key, want)

// A refund is the same call with the PAYEE's key — the refund payload's `from` is
// the payee, since the funds being moved are already the merchant's. The value is
// the human refund amount YOU chose, scaled by the payment's Decimals.
phase1, _ := client.Payments.RefundPrepare(ctx, rail0ID, rail0.PrepareRequest{Amount: "10.00"})
want, _ = rail0.PayloadExpectationFor(payment, "10.00")
sig, err = rail0.SignSigningPayloadFor(phase1.SigningPayload, payeeKey, want)
```

Signing helpers: `HexToPrivateKey`, **`SignTransactionFor`**, **`SignSigningPayloadFor`**,
**`SignPayoutTransfer`** (see [Payouts](#payouts-jwt)),
`PayloadExpectationFor`, `PackSignature`, `SignTransferWithAuthorization`,
`SignReceiveWithAuthorizationRaw`; `VerifyUnsignedTransaction`, `VerifySigningPayload`,
`VerifyPayoutTransfer` and `SignerAddress` run the pre-sign checks on their own, for a wallet
that signs by itself (`eth_signTypedData_v4` in a browser wallet).

#### Keys held elsewhere (KMS, HSM, remote signer)

The private key never has to be in your process. Implement `rail0.Signer` and use the functions
ending in `With`: `Auth.LoginWith`, `ClaimWith`, `RevokeAllWith`, `ProveAddressWith`,
`SignSigningPayloadWith`, `SignTransactionWith`, `SignPayoutTransferWith`,
`Payouts.SignAndSubmitWith`, `Payouts.PrepareAndSubmitWith`. The checks are the same and run
first: what fails is never sent to the signer.

```go
type kmsSigner struct {
    client  *kms.Client // AWS SDK, as an example
    keyID   string      // an ECC_SECG_P256K1 key
    address string      // its 0x address
}

func (k kmsSigner) Address() string { return k.address }

// The digest is already hashed: sign it as it is. DER, r||s and r||s||v are all accepted, so
// the answer goes back unchanged.
func (k kmsSigner) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
    out, err := k.client.Sign(ctx, &kms.SignInput{
        KeyId: &k.keyID, Message: digest,
        MessageType: types.MessageTypeDigest, SigningAlgorithm: types.SigningAlgorithmSpecEcdsaSha256,
    })
    if err != nil {
        return nil, err
    }
    return out.Signature, nil
}

client.Auth.LoginWith(ctx, signer, "api.rail0.xyz")
raw, err := rail0.SignTransactionWith(ctx, tx.UnsignedTransaction, signer,
    rail0.TxExpectation{Payment: payment, Operation: "capture", Amount: "50.00"})
```

Every signature is checked against `Address()` before it is used, so a wrong key, or a service
that hashed the digest again, fails here and not at the gateway. `rail0.NewKeySigner(key)` is a
`Signer` over a local key, for development.

**What `SignSigningPayloadFor` verifies, and why.** An EIP-3009 authorization is the
*more* dangerous of the two artifacts: the token honours it directly, with no RAIL0
involvement, for up to `message.value`. An endpoint that answered a refund prepare
with `{to: <attacker>, value: <your whole balance>}` would otherwise get exactly that
signed. Before the key touches the payload it checks the typed-data envelope:
`primaryType` is `ReceiveWithAuthorization` (authorize/charge on v1.4.0+ deployments,
and every refund) or `TransferWithAuthorization` (authorize/charge on v1.1.0–v1.3.x);
`types[primaryType]` is **exactly** the EIP-3009 struct — `address from, address to,
uint256 value, uint256 validAfter, uint256 validBefore, bytes32 nonce`, same names,
types and order; `types.EIP712Domain`, when present, is exactly `string name, string
version, uint256 chainId, address verifyingContract`; and `types` defines nothing else.
`SignSigningPayloadFor` hashes with fixed typehashes and would not care, but a browser
wallet hashes whatever `types` says — so this is what lets `VerifySigningPayload` guard
an `eth_signTypedData_v4` call. Then, in order (the rail0 CLI's rules):
`message.from` is your key's address, `domain.chainId` is the expected chain,
`domain.verifyingContract` is the expected token, `message.to` is the payment's
`rail0_contract`, and `message.value` is exactly the expected base-unit amount; it also
refuses any value, `validAfter` or `validBefore` outside the uint256 range. The first mismatch returns an error starting with
`rail0: refusing to sign:` naming the field (e.g. `(message.value)`), and no signature
is produced. It fails closed: a nil payload or a `PayloadExpectation` with any field
empty is refused rather than skipped, and `PayloadExpectationFor` refuses a human amount
when the payment's `Decimals` are unknown. Not checked: `validAfter`/`validBefore` (the
gateway derives them from the payment's expiries) and `message.nonce`, which binds the
signature to the payment terms on-chain but cannot be recomputed without the
deployment's contract version — so the bounded residual is an authorization for the
right token, chain and signer, for exactly the amount you asked. `SignSigningPayload`
(no expectation) still signs blindly and is **deprecated**; it is kept for
compatibility and signs byte-identically once the checks pass.

**What `SignTransactionFor` verifies, and why.** The gateway builds the EIP-1559
transaction and your key signs it, so a compromised or misconfigured endpoint could
otherwise have that key sign anything — an `approve(spender, MAX)` on the token, a
`capture` answered to a `void` prepare, a capture for more than you asked.
`SignTransactionFor` checks the transaction **before** the key touches it, against data
you already hold (no extra request): `value` is zero (every RAIL0 operation is
value-0), `chain_id` is the payment's chain, `from` is your key's address, `to` is a
well-formed address equal to the payment's `rail0_contract` (an empty `to` would be a
contract creation, so a missing `to` or `rail0_contract` refuses), the 4-byte selector is the RAIL0 function for `Operation`
(the selectors are derived from the contract's function signatures, `Rail0Selectors`,
and pinned against its ABI in the test suite), the first calldata word is the payment's
`rail0_id`, and — for `capture` and `refund` — the amount word equals `Amount` scaled by
the payment's `Decimals`. The first mismatch returns an error starting with
`rail0: refusing to sign:` naming the field, and no signature is produced. It fails
closed: a capture/refund with no `Amount`, or a payment with unknown `Decimals`, is
refused rather than skipped, so read the payment with `Payments.Get` first. `to` is a
consistency check only — the address comes from the same gateway — which is why the
calldata binding to this payment's id and operation is what closes a swapped
transaction. `SignTransaction` (no expectation) still signs blindly and is
**deprecated**.

#### Capping the network fee

The checks above bind what the transaction does, not what it costs. Set `MaxFeeWei` on
`TxExpectation` or `PayoutTransferExpectation` to refuse one whose fee could go too high:
`gas_limit × max_fee_per_gas`, the most the chain can charge. With a limit set, a
transaction missing either field is refused too; without one, nothing is checked.

The unit is the chain's native base unit. **On Arc the native token is USDC with 18
decimals**, not the 6 of its ERC-20 side: 0.20 USDC is `200000000000000000`.
Gas prices move, so leave a margin: on Arc Testnet this ceiling has been seen above 0.08 USDC.

```go
maxFee, _ := rail0.ToBaseUnits("0.20", 18)
limit, _ := new(big.Int).SetString(maxFee, 10)
raw, err := rail0.SignTransactionFor(tx.UnsignedTransaction, key, rail0.TxExpectation{
    Payment: payment, Operation: "capture", Amount: "10.50", MaxFeeWei: limit,
})
```

**The gateway builds the payload; you sign it verbatim.** Only the gateway knows
which contract version a payment lives on, and the version selects the typehash
(`primaryType`) and the domain. `SignSigningPayloadFor` takes both from the payload, so
a contract change — rail0#58 moves authorize/charge to `ReceiveWithAuthorization` —
needs no change here. The field layout is EIP-3009's own and the same on every
version, which is why `VerifySigningPayload` pins it. An unrecognised `primaryType`
returns an error naming the version skew rather than falling back, because a
guessed typehash yields a *valid* signature over the wrong digest: it reports
success and fails only on-chain, after gas, looking like a bad key.

`SignAuthorize`, `SignCharge` and `SignReceiveWithAuthorization` are **deprecated**
for that reason — they rebuild the digest from a `PaymentConfig`.
`SignTransferWithAuthorization` and `SignReceiveWithAuthorizationRaw` remain as
low-level escape hatches for talking to an EIP-3009 token outside a RAIL0 payment.

### Stablecoin registry

`ChainInfo(chain)`, `EIP3009Tokens(chain)`, and `EIP2612Tokens(chain)` expose a
static registry of known stablecoins per chain (RAIL0 requires EIP-3009 support). Arc
mainnet is `arc` (chain id 5042), its testnet `arc-testnet`. USDC on `celo` is
`0xcebA9300f2b948710d2653dD7B07f33A8B32118C`: the address listed up to v1.13.1 was wrong, with
no contract behind it.

## Amounts

Convert between a human decimal and the token's base-unit integer string with
string math (no float rounding):

```go
b, _ := rail0.ToBaseUnits("1.50", 6) // "1500000" (USDC has 6 decimals)
rail0.FormatAmount("1500000", 6)      // "1.5"     (trailing zeros trimmed)
```

More fractional digits than the token has is an **error**, not a truncation: the gateway 422s an amount a token cannot express, so dropping the extra digits would send a different amount than you wrote. Trailing zeros do not count: `"10.50000000"` is `10500000` at 6 decimals. A malformed amount errors too.

`decimals` is bounded to `0..78` (78 is the digit count of the uint256 maximum, so no real token exceeds it): `ToBaseUnits` returns an error outside that range, and `FormatAmount` — display-only, with no error to return — gives back the raw base-unit value unchanged. A malicious or broken gateway answering a huge `decimals` therefore cannot make either function hang or allocate without bound.

Which `decimals` to pass comes on the payment itself: `Payment.Decimals` (`*int`)
is the token's decimals, on list rows, the detail and the payment embedded in
`Disputes.List` — so rendering `Amount`, `CapturableAmount` and `RefundableAmount`
needs no `Tokens.List` join and no per-row `Payments.Get`:

```go
if p.Decimals != nil {
    fmt.Println(rail0.FormatAmount(p.Amount, *p.Decimals))
}
```

`Decimals` is nil only when the gateway cannot resolve the token (a contract it has
not loaded, a token deleted outright). Fall back to `Tokens.List` then, matching on
the payment's `Token` **together with** its `ChainID` — a token address identifies a
token only within one chain.

## Events (JWT)

The account's event feed — `GET /events`, own account only: the webhook topics as a list to
**poll**, whether or not a webhook subscribes to them. Each item (`Event`) is the body a
webhook delivery of that event POSTs: `ID`, `EmittedAt`, `Topic`, and `Payment` +
`Transaction`, `Payout` or `PayoutDestination`. The `ID` is the same in every delivery of
the event, so a client that also takes webhooks dedupes on it.

Pages are **oldest first**. Keep the `ID` of the last event handled and pass it as `After`;
`Meta.NextCursor` is set when more are waiting (ask again at once with it), empty when
caught up (ask again later with the last ID). `Since` (ISO-8601) starts a first call
without the backlog; `Topics` filters. Events are kept 30 days and appear about two
seconds after they happen.

```go
after := lastHandledID // "" on the very first run
for {
    page, err := client.Events.List(ctx, rail0.ListEventsParams{
        After:  after,
        Topics: []string{"payments.captured", "payouts.failed"},
    })
    if err != nil {
        return err
    }
    for _, ev := range page.Data {
        handle(ev)
        after = ev.ID
    }
    if page.Meta.NextCursor == "" {
        break // caught up: poll again later from `after`
    }
}
```

`client.Events.All` does the inner walk: it yields every event from `After` until caught up.

## Webhooks (JWT)

One subscription covers a **set** of topics: one shared secret, one circuit breaker,
however many events. The delivery names the event that fired in `X-Rail0-Topic`.

```go
// Create — response includes the one-time SharedSecret
wh, _ := client.Webhooks.Create(ctx, rail0.CreateWebhookRequest{
    Name:        "orders",
    CallbackURL: "https://example.com/hook",
    Topics: []string{
        rail0.TopicPaymentsAuthorized,
        rail0.TopicPaymentsCaptured,
        rail0.TopicPaymentsVoided,
        rail0.TopicPaymentsRefunded,
    },
})
secret := wh.SharedSecret

// List with filters — `Topic` asks which subscriptions INCLUDE that event
active := true
hooks, _ := client.Webhooks.List(ctx, rail0.ListWebhooksParams{Topic: rail0.TopicPaymentsFailed, Active: &active})

// Lifecycle. Topics REPLACES the set (so it is also how a topic is removed) and never
// touches the secret. Two subscriptions on one CallbackURL must not overlap — the
// gateway answers 409 and names the topic that collided.
client.Webhooks.Update(ctx, wh.ID, rail0.UpdateWebhookRequest{Name: "renamed"})
client.Webhooks.Disable(ctx, wh.ID)
client.Webhooks.Enable(ctx, wh.ID)
client.Webhooks.ResetCircuit(ctx, wh.ID)
rotated, _ := client.Webhooks.RotateSecret(ctx, wh.ID) // rotated.SharedSecret

// Delivery attempts
cbs, _ := client.Webhooks.EventCallbacks(ctx, wh.ID, rail0.ListEventCallbacksParams{Status: "failed"})

// Replay a recorded attempt's exact payload (202, delivered asynchronously)
res, _ := client.Webhooks.Redeliver(ctx, wh.ID, cbs.Data[0].ID) // res.Status == "queued"

// Send a test event now: signed like a real one, topic "webhooks.test", no payment. One
// attempt, not in the delivery log; it works on a disabled webhook too. A refusal by your
// endpoint is a result, not an error.
test, _ := client.Webhooks.Test(ctx, wh.ID)
if !test.Delivered {
    log.Println(test.ResponseCode, test.ErrorReason)
}

client.Webhooks.Delete(ctx, wh.ID)
```

**Recovering missed deliveries.** Every event callback stores the payload it sent, so
`Redeliver` can replay one after the endpoint was down or the circuit opened. The replay
is the same payload verbatim, with the same embedded event id so a consumer that already
processed it can deduplicate, under a fresh timestamped signature. The gateway only
*queues* it: delivery runs through the normal dispatcher (SSRF checks, retries, circuit
accounting), and a **disabled webhook, including one whose circuit opened, drops the
replay**. Call `Enable` or `ResetCircuit` first, then watch `EventCallbacks` for the new
attempt. A callback recorded before payloads were stored has nothing to replay and
answers `404`.

Topics: `payments.created`, `payments.signed`, `payments.authorized`,
`payments.charged`, `payments.captured`, `payments.voided`,
`payments.released`, `payments.refunded`, `payments.authorization_expiring`,
`payments.expired`, `payments.failed`, `payments.disputed`, `payments.dispute_closed`
(also available as `rail0.TopicPayments*` constants).

`payments.authorization_expiring` (`rail0.TopicPaymentsAuthorizationExpiring`) is the
advance warning of `payments.expired`: the last chance to capture, where
`payments.expired` says the chance is gone. The gateway sends it **once per
payment**, `AUTHORIZATION_EXPIRING_NOTICE` seconds (default 24h) before
`authorization_expiry`, for a payment that can still be captured (`authorized`,
`partially_captured` or `partially_refunded`) and still holds escrow. It is not a
status change, and its payload's `transaction` is null.

What to act on rides every delivery's `payment` object, on **every** topic:
`capturable_amount` (base units left to capture) and `authorization_expiry` (epoch
seconds) — the same fields as `rail0.Payment.CapturableAmount` and
`AuthorizationExpiry`. The time left is `authorization_expiry` minus the payload's
`emitted_at`.

### Verifying a delivery

Every delivery carries `X-Rail0-Topic`, `X-Rail0-Timestamp` and
`X-Rail0-Signature` — a hex HMAC-SHA256 over `"{timestamp}.{body}"` keyed with the
webhook's shared secret. `VerifyWebhookRequest` does the compare in constant
time and enforces the ±5 min freshness window (`rail0.WebhookToleranceSecs`), so
there is no need to hand-roll it:

```go
func handler(w http.ResponseWriter, r *http.Request) {
    body, _ := io.ReadAll(r.Body) // the RAW body: verify before any JSON re-parse
    if !rail0.VerifyWebhookRequest(secret, body, r.Header) {
        http.Error(w, "invalid signature", http.StatusUnauthorized)
        return
    }
    // …handle r.Header.Get(rail0.HeaderWebhookTopic)
}
```

`VerifyWebhookSignature(secret, body, timestamp, signature)` checks one signature, for a
handler without an `http.Header`. A whole endpoint is in
[`examples/06-webhooks`](examples/06-webhooks/main.go).

The timestamp is inside the signed preimage, which is what bounds a replay: it
cannot be moved forward to refresh a captured delivery. This requires a gateway
sending the timestamped signature (rail0-gateway#176, from 2026-07-31) — against
an older gateway, which signed the body alone and sent no `X-Rail0-Timestamp`,
every delivery fails verification.

**Rotating the secret without a gap.** After `RotateSecret` the gateway keeps the
replaced key for a grace window (`WEBHOOK_SECRET_GRACE`, one hour by default): inside
it every delivery carries `X-Rail0-Signature` under the new key **and**
`X-Rail0-Signature-Previous` (`rail0.HeaderWebhookSignaturePrevious`) under the old
one, so an endpoint verifies with whichever key it has deployed and nothing in flight at
rotation becomes unverifiable. `VerifyWebhookRequest` accepts either, so deploy the new
secret at your pace within the window.

A second rotation inside the window drops the oldest key.

## Sorting

List endpoints accept a `Sort` field using JSON:API convention:

- `"created_at"` — ascending
- `"-created_at"` — descending
- `"-created_at,amount"` — multiple fields, left-to-right priority

## Configuration

```go
client := rail0.NewClient(rail0.ClientOptions{
    BaseURL:    "https://api.rail0.xyz",
    Token:      token, // Authorization: Bearer <token> (or use Headers / SetToken)
    Timeout:    30 * time.Second,
    MaxRetries: 3,
    RetryDelay: 200 * time.Millisecond,
    RetryOn429:    true,            // retry 429s, waiting the server's Retry-After
    RetryAfterCap: 60 * time.Second, // longest Retry-After to honour (default 60s)
    Logger:        rail0.DebugLogger,
})
```

Network errors and timeouts are retried up to `MaxRetries` with exponential backoff, on a
`GET` **only**. A write is never sent again: the failure does not say whether the gateway
carried it out, so check the resource before repeating it. HTTP errors are **not** retried
by default.

A `2xx` whose **body is lost** (the connection drops or times out after the headers, or an
empty body where a result is expected) is a network error too, never an empty result, and
follows the same rule.

A write **does not follow redirects**: it fails with `ErrRedirectRefused`, naming the
target, because `net/http` would have sent it on as a `GET` and read the answer as done.
Set `BaseURL` to the final `https` address.

`rail0.DebugLogger` prints no body. A `Logger` of your own receives them **raw**
(signatures, session tokens, webhook secrets): mask them before writing them anywhere.

### Rate limits

The gateway throttles the public surface **per IP** (100 requests / 60s by default) and
everything authenticated **per session**, keyed on the JWT subject (300 / 60s). Over budget
it answers `429` with `code: "rate_limited"`, a `Retry-After`, and — since
rail0-gateway#201 — `RateLimit-Limit`/`-Remaining`/`-Reset` on *every* response, so a
client with work to pace can slow down instead of discovering the wall.

`APIError.RetryAfter` carries the header. Read it when you handle the error yourself, or
set `RetryOn429` and let the client wait:

- **`RetryOn429` works on its own.** It used to need `MaxRetries > 0` as well, which made
  it a silent no-op for anyone who set only this flag. On its own it allows one retry, of a
  429 and nothing else; with `MaxRetries` it uses that budget.
- **`Retry-After` is clamped** by `RetryAfterCap` (60s default): a gateway older than
  rail0-gateway#201 sends its whole throttle period rather than the time left in the
  window, so a limit hit one second in would otherwise park the request for the full 60.
- **The wait is jittered**, and never shortened below what it is for: additive on a
  server-instructed wait (scaling a `Retry-After` down means retrying before the window it
  named has passed), equal jitter — half fixed, half random — on a guessed one. Jitter
  matters because callers align: rail0-admin proxies every merchant over ONE session, so
  they share the bucket, are told the same number, and would otherwise wake together.
- **A 429 is the only status retried**, on any method including `POST`, because the gateway
  rejects it in middleware *before* the request reaches the application: nothing ran, so
  nothing can run twice. That is not true of a 502 or a timeout on a capture, where the
  broadcast may already be in flight.

The wait also respects the context: a cancelled `ctx` ends the request rather than sleeping
it out.

## Error handling

```go
_, err := client.Payments.Authorize(ctx, rail0ID, params)
if err != nil {
    var apiErr *rail0.APIError
    if errors.As(err, &apiErr) {
        fmt.Println(apiErr.Code)   // branch on this: "insufficient_token_balance"
        fmt.Println(apiErr.Title)  // short label: "Not enough balance"
        fmt.Println(apiErr.Detail) // a sentence you can show a user verbatim
        fmt.Println(apiErr.Hint()) // this SDK's own extra advice, "" when it has none
        if apiErr.Status == 429 {
            time.Sleep(apiErr.RetryAfter) // parsed from the Retry-After header (0 if absent)
        }
    }
}
```

**`Code` is the only field to branch on.** `Title` and `Detail` come from the
gateway's error catalogue, so the same condition always reads the same way whichever
endpoint surfaced it; `Detail` is written to be shown to a user as-is. `Message` is
`Detail` under its older name, kept so existing callers keep compiling. An error answer
without a code (a proxy's page, an empty body) has the code `unknown_error`
(`rail0.CodeUnknownError`) and its `Status`. `Body` is the whole answer, for the codes that
carry more fields.

A `2xx` whose body is not what the call expects (not JSON, an array for an object, a
payment without its `id`) is a `*rail0.UnexpectedResponseError`, never an empty result and
never retried. On a write it does not mean that nothing happened: read the resource back
first.

`apiErr.Hint()` (or `rail0.DescribeError(code)`) is this SDK's own local advice, a
*supplement* to `Detail` rather than a replacement — present only for codes worth
adding a next step to, `""` otherwise.

The codes span four families, and the last two are the ones most requests actually
hit — neither is raised by RAIL0 itself:

| Family | Examples |
| --- | --- |
| Request & state guards | `not_capturable`, `amount_exceeds_refundable`, `not_the_payee` |
| RAIL0 custom errors | `not_payee`, `already_captured`, `refund_expired` |
| Token reverts | `insufficient_token_balance`, `invalid_token_signature`, `authorization_already_used` |
| Broadcast rejections | `insufficient_gas_funds`, `nonce_too_low`, `replacement_underpriced` |

A **failed transaction** carries the same triple as `ErrorCode`, `ErrorTitle` and
`ErrorDetail`, whether it reverted on-chain or was refused before broadcast — so both
render through one code path.

## Development

```bash
go test ./...
go build ./...
```

> Note: `types_gen.go` is generated from the gateway's OpenAPI document
> (`rail0-gateway/docs/openapi.json`) by `gen/generate.go` — the domain types and the
> dispute-reason dictionaries (read from the `DisputeOpenReason`,
> `DisputeCloseReason` and `DisputeSystemCloseReason` schemas' `x-enum-descriptions`
> / `x-enum-bytes32`). Do not hand-edit it — after a gateway API change, regenerate it
> (`RAIL0_SCHEMA_PATH` points it at another `openapi.json`):
>
> ```bash
> go run gen/generate.go
> ```
>
> The client method files (`auth.go`, `accounts.go`, `payments.go`, `disputes.go`, `wallets.go`,
> `payment_methods.go`, `webhooks.go`, `payouts.go`, `analytics.go`, `health.go`, `chains.go`,
> `tokens.go`), the transport (`http.go`, `response.go`, `error.go`), the waits and walks
> (`wait.go`, `iterate.go`), the signing helpers and pre-sign checks (`signing.go`, `transaction.go`,
> `tx_verify.go`), and the stablecoin
> registry (`stablecoins.go`) are hand-maintained and never overwritten by the
> generator.

## Releasing

A release is an approved pull request: merging it is what tags the module.

**Pull requests do not target `main` one by one: they go into a milestone.** The next
release has a GitHub milestone ("Next release") and a branch, `release/milestone`, cut from `main`. Change pull requests target `release/milestone` and carry the milestone; CI runs on
them, and the developer merges into the branch only what is meant to ship. One pull
request, `release/milestone` → `main`, carries the release, so a single approval covers the
whole milestone. Run `bin/release-prepare` on `release/milestone` (clean, pushed, containing
`origin/main` but for the merges of its earlier releases, its pull request into `main`
open): the pull requests merged into the
branch decide the version and fill the notes, together with anything merged on `main`
since the last tag. The release pull request is merged with a merge commit and
`release/milestone` is kept (never deleted: that would close the pull requests targeting
it). The release's merge commit lands on `main` only, and the milestone carries on
without it: `bin/release-prepare` accepts a `main` ahead of the milestone by the merges of
its own earlier releases, and refuses anything else `main` holds (merge `main` in first).

**The release pull request says what it releases.** Two things, both checked or written
by `bin/release-prepare`:

- **A summary, written by its author** at the top of the description: a few lines saying
  what the release brings, what is new and what does not change. The script writes its
  own block (notes, version, how the release happens) below it, between
  `<!-- release:start -->` markers, and keeps everything above on every re-run, so the
  summary is written once and updated when more is merged. It is the first thing shown in
  the pull request, in the message of its merge commit and in every preview. Without one
  (an empty description, only a comment, or a placeholder) a real run **refuses** before
  it commits or pushes anything; `--dry-run` warns and lists what the release contains,
  which is what to write the summary from.
- **A title written by the script**:
  `Release vX.Y.Z: <the first pull request that decided the version> and N more`. It is
  rewritten on every run, so it follows what is merged.

1. `bin/release-prepare`, on an up-to-date, clean `main`. It computes the version from the titles of the pull requests merged since the last tag
   (Conventional Commits): a breaking change — `!` after the type, as in `feat(api)!:`, or a
   `BREAKING CHANGE:` footer — makes it a major, any `feat` a minor, anything else a patch,
   and it refuses when nothing merged. `bin/release-prepare minor` (or `patch`, `major`,
   `X.Y.Z`) sets it by hand instead. The release PR says which pull requests decided it.
   It then bumps `Version` in `version.go`, writes the release notes
   from the pull requests merged since the last tag, and opens `chore(release): vX.Y.Z`.
   `--dry-run` prints all of it and writes nothing.

   **Or on a feature branch**, to release a change in the same review: run it on a clean
   branch that is pushed, contains `origin/main` and has an open pull request into `main`.
   The bump is committed and pushed on that branch (`chore(release): vX.Y.Z`), the pull
   request's own title counts toward the version, gets a line in the notes and gains a
   ` (release vX.Y.Z)` suffix, and the
   notes go into its description between `<!-- release:start -->` markers — the text above
   them is kept. Re-run it after new commits or a merge of `main`: it refreshes the version
   and the notes instead of bumping twice. One approval then covers the change and its
   release. The `New release version` check ([`.github/workflows/release-version.yml`](.github/workflows/release-version.yml))
   stays red on the pull request until it carries a version greater than the latest
   `vX.Y.Z` tag, so a release pull request cannot look ready without its version. A draft
   is not checked: open the pull request as a draft, run `bin/release-prepare`, then mark
   it ready, and the check runs once, on the version it then carries.
2. Review the pull request (edit the notes in its body if needed), approve and merge it.
   The approval must come from a reviewer **who neither opened the pull request nor wrote
   any of its changes** (its commits, co-authored commits, and the pull requests merged
   into the milestone), on its final commit: release.yml checks it before publishing anything and stops otherwise —
   an admin merge that bypassed the review, a direct push to `main` or a resume of an
   unapproved release publishes nothing.
3. `.github/workflows/release.yml` runs on that push to `main`: CI again on the release
   commit, then the tag `vX.Y.Z` (which is what publishes a Go module) and the GitHub
   release (notes from the pull request), then a Slack message.

A merge that does not change the version releases nothing; never push a `v*` tag by hand.
`rail0.Version` reports the module's own version. If a run stops halfway, Actions →
release → Run workflow (on `main`) resumes it.

One-time settings (repository admins):

- environment `release` (Settings → Environments), deployment limited to `main`;
- a tag ruleset on `v*`: block updates and deletions, restrict creation to GitHub Actions
  and admins;
- branch protection on `main`: required `ci` check, "Include administrators";
- the Slack channel: `release.yml` posts through the `PIPELINE_SLACK_CHANNEL_WEBHOOK_URL`
  secret, named in one place (the `announce` job).

## License

[MIT](LICENSE)
