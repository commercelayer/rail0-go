package rail0

import (
	"context"
	"errors"
	"fmt"
	"strings"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

// Signer is a key that may live elsewhere: a KMS, an HSM, a remote signer. Every function
// and method ending in With takes one where its namesake takes a private key, and runs the
// same checks before the signer is asked for anything.
type Signer interface {
	// Address is the 0x address of the key. Every signature is checked against it.
	Address() string
	// SignDigest signs a 32-byte digest AS IT IS: it is already a keccak-256, never hash it
	// again. The answer is r || s (64 bytes), r || s || v (65) or DER, so the raw output of a
	// KMS can be returned unchanged: the recovery id and the low-s form Ethereum requires are
	// worked out by the SDK.
	SignDigest(ctx context.Context, digest []byte) ([]byte, error)
}

// NewKeySigner is a Signer over a private key held in memory (32 raw bytes, see
// HexToPrivateKey), for code that takes a Signer and runs without a KMS in development.
func NewKeySigner(privateKey []byte) (Signer, error) {
	if _, err := SignerAddress(privateKey); err != nil {
		return nil, err
	}
	address, err := privateKeyToEthAddress(privateKey)
	if err != nil {
		return nil, err
	}
	return keySigner{key: secp.PrivKeyFromBytes(privateKey), address: address}, nil
}

type keySigner struct {
	key     *secp.PrivateKey
	address string
}

func (k keySigner) Address() string { return k.address }

func (k keySigner) SignDigest(_ context.Context, digest []byte) ([]byte, error) {
	compact := ecdsa.SignCompact(k.key, digest, false) // v || r || s
	return append(compact[1:], compact[0]), nil
}

// String keeps the key out of a log that prints the signer.
func (k keySigner) String() string   { return "rail0.Signer(" + k.address + ")" }
func (k keySigner) GoString() string { return k.String() }

// SignSigningPayloadWith is SignSigningPayloadFor for a key held elsewhere: the payload is
// checked against want first, and a payload that fails is never sent to the signer.
//
//	want, _ := rail0.PayloadExpectationFor(payment, "10.00")
//	sig, err := rail0.SignSigningPayloadWith(ctx, phase1.SigningPayload, kms, want)
func SignSigningPayloadWith(ctx context.Context, sp *SigningPayload, signer Signer, want PayloadExpectation) (Eip3009Signature, error) {
	address, err := addressOf(signer)
	if err != nil {
		return Eip3009Signature{}, err
	}
	if want.Signer != "" && !strings.EqualFold(string(want.Signer), address) {
		return Eip3009Signature{}, refuse("the expected signer %s is not the signing key's address %s", want.Signer, address)
	}
	want.Signer = Address(address)
	if err := VerifySigningPayload(sp, want); err != nil {
		return Eip3009Signature{}, err
	}
	digest, err := payloadDigest(sp)
	if err != nil {
		return Eip3009Signature{}, err
	}
	compact, err := signWith(ctx, signer, digest)
	if err != nil {
		return Eip3009Signature{}, err
	}
	return eip3009Signature(compact), nil
}

// SignTransactionWith is SignTransactionFor for a key held elsewhere: the transaction is
// checked against want first, and one that fails is never sent to the signer.
//
//	raw, err := rail0.SignTransactionWith(ctx, prep.UnsignedTransaction, kms, rail0.TxExpectation{
//	    Payment: payment, Operation: "capture", Amount: "50.00",
//	})
func SignTransactionWith(ctx context.Context, unsignedJSON string, signer Signer, want TxExpectation) (string, error) {
	address, err := addressOf(signer)
	if err != nil {
		return "", err
	}
	if err := VerifyUnsignedTransaction(unsignedJSON, address, want); err != nil {
		return "", err
	}
	return signTransactionWith(ctx, unsignedJSON, signer)
}

// SignPayoutTransferWith is SignPayoutTransfer for a key held elsewhere, with the same
// checks before the signer is asked. Payouts.PrepareAndSubmitWith does the whole payout.
func SignPayoutTransferWith(ctx context.Context, unsignedJSON string, signer Signer, want PayoutTransferExpectation) (string, error) {
	address, err := addressOf(signer)
	if err != nil {
		return "", err
	}
	if err := VerifyPayoutTransfer(unsignedJSON, address, want); err != nil {
		return "", err
	}
	return signTransactionWith(ctx, unsignedJSON, signer)
}

// signTransactionWith signs a transaction its callers have already verified.
func signTransactionWith(ctx context.Context, unsignedJSON string, signer Signer) (string, error) {
	tx, txSigner, err := buildTransaction(unsignedJSON)
	if err != nil {
		return "", err
	}
	compact, err := signWith(ctx, signer, txSigner.Hash(tx).Bytes())
	if err != nil {
		return "", err
	}
	// go-ethereum takes r || s || recovery id.
	signed, err := tx.WithSignature(txSigner, append(compact[1:65:65], compact[0]-27))
	if err != nil {
		return "", fmt.Errorf("rail0: sign transaction: %w", err)
	}
	return encodeTransaction(signed)
}

// addressOf is the signer's address, refused when it is not one: without it nothing could
// be checked.
func addressOf(signer Signer) (string, error) {
	if signer == nil {
		return "", errors.New("rail0: the signer is nil")
	}
	address := signer.Address()
	if !isHexAddress(address) {
		return "", fmt.Errorf("rail0: the signer has no valid address (got %q)", address)
	}
	return strings.ToLower(address), nil
}

// signWith asks the signer for a signature over digest and returns it as v || r || s (v 27
// or 28), low-s, proven to be the signer address's own.
//
// The recovery id is searched rather than read: a KMS gives none, and others write it as
// 0/1 or 27/28. A signature of any other key is an error here instead of being sent, which
// is also how a signer that hashed the digest again is caught.
func signWith(ctx context.Context, signer Signer, digest []byte) ([]byte, error) {
	address, err := addressOf(signer)
	if err != nil {
		return nil, err
	}
	raw, err := signer.SignDigest(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("rail0: signer: %w", err)
	}
	r, s, ok := parseSignature(raw)
	if !ok {
		return nil, errors.New("rail0: the signer returned no usable signature: want r||s, r||s||v or DER")
	}
	if s.IsOverHalfOrder() {
		s.Negate()
	}
	compact := make([]byte, 65)
	r.PutBytesUnchecked(compact[1:33])
	s.PutBytesUnchecked(compact[33:65])
	for _, v := range []byte{27, 28} {
		compact[0] = v
		pub, _, err := ecdsa.RecoverCompact(compact, digest)
		if err != nil {
			continue // no point for this recovery id
		}
		if strings.EqualFold(checksumAddress(keccak256(pub.SerializeUncompressed()[1:])[12:]), address) {
			return compact, nil
		}
	}
	return nil, fmt.Errorf("rail0: the signature returned by the signer is not one of %s", address)
}

func parseSignature(raw []byte) (r, s secp.ModNScalar, ok bool) {
	if len(raw) == 64 || len(raw) == 65 {
		overflow := r.SetByteSlice(raw[:32])
		overflow = s.SetByteSlice(raw[32:64]) || overflow
		return r, s, !overflow && !r.IsZero() && !s.IsZero()
	}
	sig, err := ecdsa.ParseDERSignature(raw)
	if err != nil {
		return r, s, false
	}
	return sig.R(), sig.S(), true
}
