package rail0

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/crypto"
)

// A key held elsewhere must produce exactly what the local key does, whatever form its
// service answers in, and must never be asked for something that fails the checks.

// fakeKMS signs with a local key and answers in one of the forms a service may use.
type fakeKMS struct {
	Signer
	form  func(sig []byte) []byte
	err   error
	calls int
}

func (k *fakeKMS) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	k.calls++
	if k.err != nil {
		return nil, k.err
	}
	sig, err := k.Signer.SignDigest(ctx, digest)
	if err != nil || k.form == nil {
		return sig, err
	}
	return k.form(sig), nil
}

func newKMS(t *testing.T, hexKey string, form func([]byte) []byte) *fakeKMS {
	t.Helper()
	key, err := HexToPrivateKey(hexKey)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewKeySigner(key)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeKMS{Signer: signer, form: form}
}

func scalars(sig []byte) (r, s secp.ModNScalar) {
	r.SetByteSlice(sig[:32])
	s.SetByteSlice(sig[32:64])
	return r, s
}

// derOf writes DER by hand, so a high s survives: the library's own serializer lowers it.
func derOf(r, s secp.ModNScalar) []byte {
	integer := func(n secp.ModNScalar) []byte {
		b := n.Bytes()
		v := bytes.TrimLeft(b[:], "\x00")
		if v[0] >= 0x80 {
			v = append([]byte{0}, v...)
		}
		return append([]byte{0x02, byte(len(v))}, v...)
	}
	body := append(integer(r), integer(s)...)
	return append([]byte{0x30, byte(len(body))}, body...)
}

var signatureForms = map[string]func([]byte) []byte{
	"r||s||v 27/28": nil,
	"r||s":          func(sig []byte) []byte { return sig[:64] },
	"r||s||v 0/1":   func(sig []byte) []byte { return append(sig[:64:64], sig[64]-27) },
	"DER":           func(sig []byte) []byte { r, s := scalars(sig); return ecdsa.NewSignature(&r, &s).Serialize() },
	"DER, high s":   func(sig []byte) []byte { r, s := scalars(sig); s.Negate(); return derOf(r, s) },
	"r||s, high s": func(sig []byte) []byte {
		r, s := scalars(sig)
		s.Negate()
		rb, sb := r.Bytes(), s.Bytes()
		return append(rb[:], sb[:]...)
	},
}

func TestExternalSignerSignsLikeTheLocalKey(t *testing.T) {
	ctx := context.Background()
	key, _ := HexToPrivateKey(verifyKeyHex)
	for name, form := range signatureForms {
		t.Run(name, func(t *testing.T) {
			kms := newKMS(t, verifyKeyHex, form)
			sp := signingPayloadFor(nil)
			got, err := SignSigningPayloadWith(ctx, sp, kms, payloadWant())
			want, _ := SignSigningPayloadFor(sp, key, payloadWant())
			if err != nil || got != want {
				t.Errorf("payload: got %v, %v; want %v", got, err, want)
			}
			// Several nonces, so that both recovery ids come up.
			for nonce := range 12 {
				unsigned := unsignedFor(t, "void", map[string]any{"nonce": nonce})
				got, err := SignTransactionWith(ctx, unsigned, kms, expectation("void", ""))
				want, _ := SignTransactionFor(unsigned, key, expectation("void", ""))
				if err != nil || got != want {
					t.Fatalf("transaction %d: got %s, %v; want %s", nonce, got, err, want)
				}
			}
		})
	}
}

func TestExternalSignerIsNotAskedForWhatFailsTheChecks(t *testing.T) {
	ctx := context.Background()
	kms := newKMS(t, verifyKeyHex, nil)
	badPayload := payloadWant()
	badPayload.Value = "999999"
	badSigner := payloadWant()
	badSigner.Signer = "0x9999999999999999999999999999999999999999"
	badPayout := payoutWant()
	badPayout.To = "0x2222222222222222222222222222222222222222"

	_, e1 := SignSigningPayloadWith(ctx, signingPayloadFor(nil), kms, badPayload)
	_, e2 := SignSigningPayloadWith(ctx, signingPayloadFor(nil), kms, badSigner)
	_, e3 := SignTransactionWith(ctx, unsignedFor(t, "void", nil), kms, expectation("release", ""))
	_, e4 := SignPayoutTransferWith(ctx, unsignedTransfer(t, nil), newKMS(t, payoutTestKey, nil), badPayout)
	for i, err := range []error{e1, e2, e3, e4} {
		if err == nil || !strings.Contains(err.Error(), "refusing to sign") {
			t.Errorf("case %d: err = %v", i+1, err)
		}
	}
	if kms.calls != 0 {
		t.Errorf("the signer was asked %d times", kms.calls)
	}
}

type badAddress struct{ Signer }

func (badAddress) Address() string { return "0x12" }

func TestExternalSignerWrongAnswers(t *testing.T) {
	sign := func(s Signer) error {
		_, err := SignTransactionWith(context.Background(), unsignedFor(t, "void", nil), s, expectation("void", ""))
		return err
	}
	// The right address over somebody else's key.
	other := newKMS(t, strings.Repeat("11", 32), nil)
	mixed := struct {
		addressOnly
		digestOnly
	}{addressOnly{verifySigner}, digestOnly{other}}
	if err := sign(mixed); err == nil || !strings.Contains(err.Error(), "is not one of") {
		t.Errorf("another key: %v", err)
	}
	for _, junk := range [][]byte{nil, {1, 2}, make([]byte, 64), bytes.Repeat([]byte{0xff}, 65)} {
		kms := newKMS(t, verifyKeyHex, func([]byte) []byte { return junk })
		if err := sign(kms); err == nil || !strings.Contains(err.Error(), "no usable signature") {
			t.Errorf("junk %x: %v", junk, err)
		}
	}
	down := newKMS(t, verifyKeyHex, nil)
	down.err = errors.New("kms is down")
	if err := sign(down); !errors.Is(err, down.err) {
		t.Errorf("the signer's own error is lost: %v", err)
	}
	if err := sign(nil); err == nil {
		t.Error("a nil signer was accepted")
	}
	if err := sign(badAddress{down}); err == nil || !strings.Contains(err.Error(), "no valid address") {
		t.Errorf("a signer without an address: %v", err)
	}
}

type addressOnly struct{ a string }

func (a addressOnly) Address() string { return a.a }

type digestOnly struct{ s Signer }

func (d digestOnly) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	return d.s.SignDigest(ctx, digest)
}

func TestKeySignerDoesNotPrintTheKey(t *testing.T) {
	kms := newKMS(t, verifyKeyHex, nil)
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if out := fmt.Sprintf(format, kms.Signer); strings.Contains(strings.ToLower(out), verifyKeyHex[4:20]) || !strings.Contains(out, "0x") {
			t.Errorf("%s prints %q", format, out)
		}
	}
}

func TestSignInWithAnExternalSigner(t *testing.T) {
	proofs := map[string]AuthRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/auth/nonces" {
			fmt.Fprint(w, `{"nonce":"abcdefgh1234","expires_at":"x"}`)
			return
		}
		var req AuthRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		proofs[r.URL.Path] = req
		fmt.Fprint(w, `{"token":"jwt","revoked_all":true,"cutoff_at":"x"}`)
	}))
	defer srv.Close()
	ctx := context.Background()
	c := NewClient(ClientOptions{BaseURL: srv.URL})
	kms := newKMS(t, verifyKeyHex, signatureForms["DER, high s"])

	_, e1 := c.Auth.LoginWith(ctx, kms, "gw.test", 5042002)
	_, e2 := c.Auth.ClaimWith(ctx, kms, "gw.test", "link", "v1")
	_, e3 := c.Auth.RevokeAllWith(ctx, kms, "gw.test")
	proof, e4 := c.Auth.ProveAddressWith(ctx, kms, "gw.test")
	if err := errors.Join(e1, e2, e3, e4); err != nil {
		t.Fatal(err)
	}
	proofs["wallet"] = AuthRequest(*proof)
	for path, statement := range map[string]string{
		"/auth": siweLoginStatement, "/claim": siweClaimStatement,
		"/auth/revoke_all": siweRevokeAllStatement, "wallet": siweWalletLinkStatement,
	} {
		p := proofs[path]
		if !strings.Contains(p.Message, statement) {
			t.Errorf("%s: statement missing in %q", path, p.Message)
		}
		// Recovered by go-ethereum, not by the SDK's own code.
		sig, _ := hex.DecodeString(strings.TrimPrefix(p.Signature, "0x"))
		if len(sig) != 65 || sig[64] < 27 {
			t.Fatalf("%s: signature %q", path, p.Signature)
		}
		sig[64] -= 27
		pub, err := crypto.SigToPub(accounts.TextHash([]byte(p.Message)), sig)
		if err != nil || !strings.EqualFold(crypto.PubkeyToAddress(*pub).Hex(), verifySigner) {
			t.Errorf("%s: recovers to another address (%v)", path, err)
		}
		if err == nil && !strings.Contains(p.Message, crypto.PubkeyToAddress(*pub).Hex()) {
			t.Errorf("%s: the address in the message is not checksummed", path)
		}
	}
	if !strings.Contains(proofs["/auth"].Message, "Chain ID: 5042002") {
		t.Error("the chain id was dropped")
	}
}

func TestPayoutWithAnExternalSigner(t *testing.T) {
	g := newPayoutGateway(t)
	srv := g.server()
	defer srv.Close()
	c := NewClient(ClientOptions{BaseURL: srv.URL, Token: "jwt"})
	req := PreparePayoutRequest{DestinationID: payoutDestID, Amount: "125.50"}
	if _, err := c.Payouts.PrepareAndSubmitWith(context.Background(), req, newKMS(t, payoutTestKey, signatureForms["DER"])); err != nil {
		t.Fatal(err)
	}
	key, _ := HexToPrivateKey(payoutTestKey)
	want, _ := SignPayoutTransfer(g.tx, key, payoutWant())
	if got := g.bodies["POST /payouts/"+payoutID+"/submit"]["signed_transaction"]; got != want {
		t.Errorf("submitted %v, want %s", got, want)
	}

	g.requests = nil
	if _, err := c.Payouts.PrepareAndSubmitWith(context.Background(), req, nil); err == nil || len(g.requests) != 0 {
		t.Errorf("a nil signer reached the gateway: %v, %v", err, g.requests)
	}
}

func TestVerifyWebhookRequest(t *testing.T) {
	body := []byte(`{"topic":"payments.captured"}`)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sign := func(secret, ts string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(ts + "." + string(body)))
		return hex.EncodeToString(mac.Sum(nil))
	}
	delivery := func(ts, signature, previous string) http.Header {
		h := http.Header{}
		h.Set(HeaderWebhookTimestamp, ts)
		h.Set(HeaderWebhookSignature, signature)
		if previous != "" {
			h.Set(HeaderWebhookSignaturePrevious, previous)
		}
		return h
	}
	rotated := delivery(ts, sign("new", ts), sign("old", ts))
	stale := strconv.FormatInt(time.Now().Unix()-WebhookToleranceSecs-5, 10)
	for name, tc := range map[string]struct {
		secret string
		header http.Header
		want   bool
	}{
		"new secret":            {"new", rotated, true},
		"old secret":            {"old", rotated, true},
		"another secret":        {"other", rotated, false},
		"blank secret":          {"", rotated, false},
		"old secret, no window": {"old", delivery(ts, sign("new", ts), ""), false},
		"old secret, stale":     {"old", delivery(stale, sign("new", stale), sign("old", stale)), false},
		"no headers":            {"new", http.Header{}, false},
	} {
		if got := VerifyWebhookRequest(tc.secret, body, tc.header); got != tc.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
