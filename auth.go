package rail0

import (
	"context"
	"encoding/hex"
	"fmt"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/ethereum/go-ethereum/common"
	siwe "github.com/spruceid/siwe-go"
)

// AuthService handles SIWE authentication.
type AuthService struct {
	http *httpClient
}

// NonceResponse is returned by GetNonce (POST /auth/nonces). The single-use nonce
// to embed in the SIWE message is carried in Nonce.
type NonceResponse struct {
	Nonce     string `json:"nonce"`
	ExpiresAt string `json:"expires_at"`
}

// AuthRequest is the body for Verify (POST /auth).
type AuthRequest struct {
	Message   string `json:"message"`
	Signature string `json:"signature"`
}

// AuthResponse is returned by Verify on success.
//
// AccountID and Name are "" for an account-less session (a SIWE-valid address
// registered to no account, e.g. a buyer). Admin is true only for an account
// holding the operator (administrators) grant: the gateway sends the field on an
// admin's session alone, so a standard login decodes as false. Visibility only —
// every gated route re-checks the grant per request.
type AuthResponse struct {
	Token     string `json:"token"`
	Address   string `json:"address"`
	AccountID string `json:"account_id"`
	Name      string `json:"name"`
	ExpiresAt string `json:"expires_at"`
	Admin     bool   `json:"admin"`
}

// LogoutResponse is returned by Logout. `Revoked` is the gateway's answer to the
// question that matters: was the token actually added to the denylist? It is
// false when the revocation could not be recorded (e.g. the denylist store was
// unreachable), and then the token REMAINS USABLE until its own expiry — a caller
// that cannot revoke should treat its copy as compromised rather than assume the
// session ended.
type LogoutResponse struct {
	Revoked bool `json:"revoked"`
}

// RevokeAllResponse is the outcome of POST /auth/revoke_all.
//
// CutoffAt is the instant the gateway recorded, and it is the field worth logging: it
// says exactly which sessions died. A boolean cannot — every session of the address
// whose iat precedes this instant is refused from now on, including the ones the
// caller never saw.
//
// The JSON names are the gateway's own (`revoked_all`, `cutoff_at`). This type used
// to read `revoked`/`cutoff`, which the gateway never sent, so even a successful call
// decoded as {false, ""}.
type RevokeAllResponse struct {
	RevokedAll bool   `json:"revoked_all"`
	CutoffAt   string `json:"cutoff_at"`
}

// GetNonce issues a single-use SIWE nonce from the API (POST /auth/nonces).
func (s *AuthService) GetNonce(ctx context.Context) (*NonceResponse, error) {
	var out NonceResponse
	if err := s.http.post(ctx, "/auth/nonces", struct{}{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Verify submits a signed SIWE message and returns a JWT on success. The returned
// token is also stashed on the shared transport, so the SAME client is immediately
// authenticated for the gated endpoints — no manual SetToken needed (equivalent to
// calling Client.SetToken(resp.Token)). Login funnels through here, so it authenticates
// the client too.
func (s *AuthService) Verify(ctx context.Context, req AuthRequest) (*AuthResponse, error) {
	return s.openSession(ctx, "/auth", req, nil)
}

// openSession posts a proof to a route that answers a session and stashes its token on
// the shared transport. An answer without a token is an error (UnexpectedResponseError)
// and leaves the client's token as it was.
func (s *AuthService) openSession(ctx context.Context, path string, body any, headers map[string]string) (*AuthResponse, error) {
	var out AuthResponse
	if err := s.http.postWithHeaders(ctx, path, body, &out, headers); err != nil {
		return nil, err
	}
	s.http.SetToken(out.Token)
	return &out, nil
}

// withoutAuthorization is the per-request headers of a call made as nobody, whatever
// session or static Authorization header the client carries.
func withoutAuthorization() map[string]string {
	return map[string]string{"Authorization": ""}
}

// SignupRequest is the body of Signup: the account's name (unique), the email the link is
// sent to, and the wallet address that must sign the claim.
type SignupRequest struct {
	Name    string `json:"name"`
	Email   string `json:"email"`
	Address string `json:"address"`
}

// SignupResponse is returned by Signup. Status is "check_your_email" whether the request
// was created or the email already has an account: the gateway does not say which.
type SignupResponse struct {
	Status string `json:"status"`
}

// Signup asks for a merchant account (POST /signup): the gateway emails a link, and the
// account exists once the link is claimed (ClaimWithKey or Claim) with the wallet named
// here.
//
// It is always sent WITHOUT the client's session: with an operator's token the same route
// is an invite (Admin.Invite). Refused with 409 account_wallet_taken or
// account_name_taken; 404 where the gateway has self-service sign-up switched off.
func (s *AuthService) Signup(ctx context.Context, req SignupRequest) (*SignupResponse, error) {
	var out SignupResponse
	if err := s.http.postWithHeaders(ctx, "/signup", req, &out, withoutAuthorization()); err != nil {
		return nil, err
	}
	return &out, nil
}

// ClaimRequest is the body of Claim. Token is the one in the emailed link (what follows
// the "#"); Message and Signature are a SIWE proof carrying the claim statement, signed by
// the wallet the request names; TermsVersion is the version of the terms the merchant
// accepted (required: 422 terms_required).
type ClaimRequest struct {
	Token        string `json:"token"`
	Message      string `json:"message"`
	Signature    string `json:"signature"`
	TermsVersion string `json:"terms_version"`
}

// Claim completes an onboarding request, from a sign-up or an operator's invite
// (POST /claim): it creates the account and returns its first session, which the client
// then holds, as after Verify. Claiming a completed request again is a login.
//
// Use it when the wallet signs elsewhere: the message must say exactly
// "Claim this RAIL0 merchant account with this wallet". ClaimWithKey does the whole
// handshake from a private key. Sent without the client's current session.
func (s *AuthService) Claim(ctx context.Context, req ClaimRequest) (*AuthResponse, error) {
	return s.openSession(ctx, "/claim", req, withoutAuthorization())
}

// ClaimWithKey is Claim from a private key: it fetches a nonce, builds and signs the SIWE
// message with the claim statement, and posts it with the link's token. The key must be
// that of the wallet the request names (422 signer_mismatch otherwise). domain and
// chainID carry the same meaning and defaults as Login.
func (s *AuthService) ClaimWithKey(ctx context.Context, privateKey []byte, domain, linkToken, termsVersion string, chainID ...int) (*AuthResponse, error) {
	signer, err := authKeySigner(privateKey)
	if err != nil {
		return nil, err
	}
	return s.ClaimWith(ctx, signer, domain, linkToken, termsVersion, chainID...)
}

// ClaimWith is ClaimWithKey for a key held elsewhere (see Signer).
func (s *AuthService) ClaimWith(ctx context.Context, signer Signer, domain, linkToken, termsVersion string, chainID ...int) (*AuthResponse, error) {
	proof, err := s.prove(ctx, signer, domain, siweClaimStatement, chainID...)
	if err != nil {
		return nil, err
	}
	return s.Claim(ctx, ClaimRequest{Token: linkToken, Message: proof.Message, Signature: proof.Signature, TermsVersion: termsVersion})
}

// Logout ends the current session by revoking the presented token server-side
// (POST /auth/logout): the gateway records the token's `jti` in its denylist, so
// the JWT stops being accepted before its `exp`.
//
// It requires the client to be authenticated — the token being revoked is the one
// on the transport — and it also CLEARS that token locally, so the client cannot
// keep sending a credential it just asked to have invalidated.
//
// Deleting a stored token without calling this leaves a bearer credential valid
// for the rest of its lifetime: whoever holds a copy keeps the session. That is
// why a caller that persists tokens (the CLI does) should revoke before
// discarding — and before switching to another gateway.
func (s *AuthService) Logout(ctx context.Context) (*LogoutResponse, error) {
	var out LogoutResponse
	if err := s.http.post(ctx, "/auth/logout", struct{}{}, &out); err != nil {
		return nil, err
	}
	s.http.SetToken("")
	return &out, nil
}

// Revoke revokes a token the caller holds without it being this client's bearer
// (POST /auth/revoke): the equivalent of Commerce Layer's POST /oauth/revoke
// (RFC 7009). The token itself is the proof, so no session is needed, and the
// token on this client's transport, if any, is left alone — unlike Logout, which
// ends the bearer and clears it.
//
// It is for a token kept elsewhere (a script, a backend, another machine, a log)
// that Logout cannot reach. The effect is a logout with that token: it is refused
// 401 token_revoked from then on, and a write-mode token also ends the session it
// was minted from.
//
// It returns nil for an expired, malformed, foreign or already-revoked token too:
// there is nothing to revoke, and one answer keeps the route from telling which
// tokens are live. The error worth handling is an *APIError with Code
// "token_store_unavailable" (503): the denylist could not be written, so the token
// is STILL USABLE until its exp — retry.
func (s *AuthService) Revoke(ctx context.Context, token string) error {
	body := struct {
		Token string `json:"token"`
	}{Token: token}
	var out struct{}
	return s.http.post(ctx, "/auth/revoke", body, &out)
}

// RevokeAll ends EVERY session of the address controlled by privateKey
// (POST /auth/revoke_all).
//
// The answer to a key you no longer trust, and Logout cannot be that answer: Logout is
// per TOKEN, so an address with five live sessions needs five tokens the caller does not
// have. This is per ADDRESS and reaches the ones it has never seen — including any an
// attacker is holding.
//
// Authorized by a FRESH SIWE PROOF of the address, not by the session: someone reacting
// to a leaked key holds the wallet, not the stolen token, so requiring the session would
// make this useless exactly when it is needed. The proof is the same handshake as Login —
// fetch a single-use nonce, build an EIP-4361 message, sign it with EIP-191
// personal_sign — but carries the REVOKE-ALL statement, so a login proof cannot be
// replayed here (the gateway answers 422 siwe_purpose_mismatch). This method used to
// post an empty body, which the gateway refused with 400 on every call. domain/chainID
// carry the same meaning and defaults as Login.
//
// The gateway records a cutoff INSTANT rather than enumerating tokens, and it is
// self-revoking: the cutoff is just after now, so the token this client may hold dies
// with the rest. The local token is therefore cleared on success, exactly as Logout does
// — the client must not keep sending a credential it just had invalidated — and the
// caller signs in again afterwards.
func (s *AuthService) RevokeAll(ctx context.Context, privateKey []byte, domain string, chainID ...int) (*RevokeAllResponse, error) {
	signer, err := authKeySigner(privateKey)
	if err != nil {
		return nil, err
	}
	return s.RevokeAllWith(ctx, signer, domain, chainID...)
}

// RevokeAllWith is RevokeAll for a key held elsewhere (see Signer).
func (s *AuthService) RevokeAllWith(ctx context.Context, signer Signer, domain string, chainID ...int) (*RevokeAllResponse, error) {
	proof, err := s.prove(ctx, signer, domain, siweRevokeAllStatement, chainID...)
	if err != nil {
		return nil, err
	}
	var out RevokeAllResponse
	if err := s.http.post(ctx, "/auth/revoke_all", AuthRequest(*proof), &out); err != nil {
		return nil, err
	}
	s.http.SetToken("")
	return &out, nil
}

// Login performs the full SIWE authentication flow:
//  1. Fetches a nonce from the API
//  2. Builds an EIP-4361 compliant message via siwe-go
//  3. Signs it with the provided private key (EIP-191 personal_sign)
//  4. Verifies the signature with the API and returns a JWT
//
// privateKey must be 32 raw bytes — use HexToPrivateKey to convert from hex.
// domain is the host of the API server (e.g. "api.rail0.xyz"). The optional
// chainID (default 1 when omitted) is the chain id embedded in the SIWE message.
// The gateway accepts 1 or the id of any chain it has active (GET /blockchains);
// anything else is refused with 422 siwe_chain_mismatch.
func (s *AuthService) Login(ctx context.Context, privateKey []byte, domain string, chainID ...int) (*AuthResponse, error) {
	signer, err := authKeySigner(privateKey)
	if err != nil {
		return nil, err
	}
	return s.LoginWith(ctx, signer, domain, chainID...)
}

// LoginWith is Login for a key held elsewhere (see Signer).
func (s *AuthService) LoginWith(ctx context.Context, signer Signer, domain string, chainID ...int) (*AuthResponse, error) {
	proof, err := s.prove(ctx, signer, domain, siweLoginStatement, chainID...)
	if err != nil {
		return nil, err
	}
	return s.Verify(ctx, AuthRequest(*proof))
}

// WalletProof is a SIWE proof-of-ownership of an address: the signed EIP-4361
// message plus its signature. It is produced by ProveAddress and submitted to
// WalletsService.Create to register a wallet (the gateway verifies the signature
// recovers to the wallet's address).
type WalletProof struct {
	Message   string
	Signature string
}

// ProveAddress runs the SIWE proof-of-ownership handshake for the address
// controlled by privateKey and returns the {message, signature} to hand to
// WalletsService.Create. It is the same handshake as Login — fetch a single-use
// nonce, build an EIP-4361 message, sign it with EIP-191 personal_sign — but
// stops short of POST /auth: it does NOT authenticate the client, because adding
// a wallet proves control of the ADDED address while the request itself is
// authorized by the caller's existing session (the two addresses may differ,
// e.g. a merchant registering several payee wallets).
//
// The message carries the WALLET-LINK statement, not the login one. This used to
// reuse Login's message verbatim, which the gateway now refuses with 422
// siwe_purpose_mismatch: a login proof is issued on every sign-in, so accepting
// it here would let anyone holding one bind that address to their own account.
//
// privateKey must be the 32-byte key OF the address being added. domain/chainID
// carry the same meaning and defaults as Login (the gateway host and, default 1,
// or the id of a chain the gateway has active) and must satisfy the gateway's SIWE policy.
func (s *AuthService) ProveAddress(ctx context.Context, privateKey []byte, domain string, chainID ...int) (*WalletProof, error) {
	signer, err := authKeySigner(privateKey)
	if err != nil {
		return nil, err
	}
	return s.ProveAddressWith(ctx, signer, domain, chainID...)
}

// ProveAddressWith is ProveAddress for a key held elsewhere (see Signer): the key OF the
// address being added.
func (s *AuthService) ProveAddressWith(ctx context.Context, signer Signer, domain string, chainID ...int) (*WalletProof, error) {
	return s.prove(ctx, signer, domain, siweWalletLinkStatement, chainID...)
}

// authKeySigner is the Signer of a raw key, refused before any request is made.
func authKeySigner(privateKey []byte) (Signer, error) {
	signer, err := NewKeySigner(privateKey)
	if err != nil {
		return nil, fmt.Errorf("rail0: derive address: %w", err)
	}
	return signer, nil
}

// prove is the shared core of the SIWE handshakes: fetch a single-use nonce, build the
// EIP-4361 message for the signer's address (uri "https://"+domain) with the given purpose
// statement, sign it with EIP-191 personal_sign. The statement is the only difference
// between the four callers.
func (s *AuthService) prove(ctx context.Context, signer Signer, domain, statement string, chainID ...int) (*WalletProof, error) {
	lower, err := addressOf(signer)
	if err != nil {
		return nil, err
	}
	address := common.HexToAddress(lower).Hex() // EIP-4361 wants the checksummed form
	nonce, err := s.GetNonce(ctx)
	if err != nil {
		return nil, fmt.Errorf("rail0: get nonce: %w", err)
	}
	msg, err := siwe.InitMessage(domain, address, "https://"+domain, nonce.Nonce, map[string]any{
		"chainId":   loginChainID(chainID...),
		"statement": statement,
	})
	if err != nil {
		return nil, fmt.Errorf("rail0: build SIWE message: %w", err)
	}
	message := msg.String()
	compact, err := signWith(ctx, signer, personalDigest(message))
	if err != nil {
		return nil, err
	}
	// r || s || v, as Ethereum expects it.
	return &WalletProof{Message: message, Signature: "0x" + hex.EncodeToString(append(compact[1:65:65], compact[0]))}, nil
}

// loginChainID resolves the optional variadic chain id to a concrete value,
// defaulting to 1 (the gateway's default SIWE login chain) when omitted or zero.
func loginChainID(chainID ...int) int {
	if len(chainID) > 0 && chainID[0] != 0 {
		return chainID[0]
	}
	return 1
}

// SIWE statements, one per PURPOSE. The gateway binds each endpoint to exactly
// one of these (SIWE_LOGIN_STATEMENT / SIWE_WALLET_LINK_STATEMENT /
// SIWE_REVOKE_ALL_STATEMENT / SIWE_CLAIM_STATEMENT) and rejects the others with 422 siwe_purpose_mismatch.
//
// They are not interchangeable and must not be collapsed back into one. A login
// signature is handed out on every sign-in; if the wallet-link endpoint also
// accepted it, anyone holding one captured login proof could bind that address
// to THEIR account. The distinct statement is what makes a proof spendable at
// exactly one endpoint.
const (
	siweLoginStatement      = "Sign in to RAIL0"
	siweWalletLinkStatement = "Add this wallet to your RAIL0 account"
	siweRevokeAllStatement  = "Sign out of RAIL0 everywhere"
	siweClaimStatement      = "Claim this RAIL0 merchant account with this wallet"
)

// privateKeyToEthAddress derives the EIP-55 checksummed Ethereum address.
func privateKeyToEthAddress(privateKey []byte) (string, error) {
	if len(privateKey) != 32 {
		return "", fmt.Errorf("private key must be 32 bytes")
	}
	privKey := secp.PrivKeyFromBytes(privateKey)
	pubBytes := privKey.PubKey().SerializeUncompressed() // 0x04 + X(32) + Y(32)
	hash := keccak256(pubBytes[1:])
	return checksumAddress(hash[12:]), nil
}

// checksumAddress applies EIP-55 checksum encoding to 20 raw address bytes.
func checksumAddress(b []byte) string {
	lower := hex.EncodeToString(b)
	hash := keccak256([]byte(lower))
	out := make([]byte, len(lower))
	for i := range lower {
		c := lower[i]
		if c >= 'a' && c <= 'f' && hash[i/2]>>(4-uint(i%2)*4)&0xf >= 8 {
			out[i] = c - 32
		} else {
			out[i] = c
		}
	}
	return "0x" + string(out)
}

// personalDigest is what EIP-191 personal_sign signs for a message.
func personalDigest(message string) []byte {
	return keccak256(fmt.Appendf(nil, "\x19Ethereum Signed Message:\n%d%s", len(message), message))
}
