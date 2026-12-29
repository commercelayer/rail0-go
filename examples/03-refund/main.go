// Refund of a captured payment, in two phases: the merchant signs the authorization to give
// the funds back, then the transaction that carries it.
//
//	MERCHANT_PRIVATE_KEY=0x… go run ./examples/03-refund <payment id>
//
// It moves real funds.

package main

import (
	"context"
	"fmt"
	"log"
	"os"

	rail0 "github.com/commercelayer/rail0-go"
)

const (
	gateway = "https://api.rail0.xyz"
	domain  = "api.rail0.xyz"

	amount = "10.00"
)

// session signs in with the private key held in an environment variable. It returns the
// client that carries the session, the key and its address.
func session(ctx context.Context, env string) (*rail0.Client, []byte, string) {
	key, err := rail0.HexToPrivateKey(os.Getenv(env))
	check(env, err)
	address, err := rail0.SignerAddress(key)
	check(env, err)
	client := rail0.NewClient(rail0.ClientOptions{BaseURL: gateway})
	_, err = client.Auth.Login(ctx, key, domain)
	check("login with "+env, err)
	return client, key, address
}

func check(step string, err error) {
	if err != nil {
		log.Fatalf("%s: %v", step, err) // an *rail0.APIError carries Code and Hint()
	}
}

func main() {
	ctx := context.Background()
	if len(os.Args) != 2 {
		log.Fatal("usage: 03-refund <payment id>")
	}
	id := os.Args[1]
	merchant, merchantKey, _ := session(ctx, "MERCHANT_PRIVATE_KEY")

	payment, err := merchant.Payments.Get(ctx, id)
	check("get", err)

	// Phase 1, no signature: the payload the merchant signs, checked first.
	phase1, err := merchant.Payments.RefundPrepare(ctx, id, rail0.PrepareRequest{Amount: amount})
	check("prepare the authorization", err)
	want, err := rail0.PayloadExpectationFor(payment, amount)
	check("amount", err)
	sig, err := rail0.SignSigningPayloadFor(phase1.SigningPayload, merchantKey, want)
	check("sign the authorization", err)

	// Phase 2, with the signature: the transaction.
	// The merchant prepares, signs and submits the refund.
	refund, err := merchant.Payments.RefundPrepare(ctx, id, rail0.PrepareRequest{
		Amount: amount, Signature: rail0.PackSignature(sig),
	})
	check("prepare the refund", err)
	refundTx, err := rail0.SignTransactionFor(refund.UnsignedTransaction, merchantKey,
		rail0.TxExpectation{Payment: payment, Operation: "refund", Amount: amount})
	check("sign the refund", err)
	_, err = merchant.Payments.Refund(ctx, id, rail0.SubmitTransactionRequest{SignedTransaction: refundTx})
	check("submit the refund", err)

	// A partial refund leaves the status as it was; a full one ends in "refunded".
	after, err := merchant.Payments.WaitUntilSettled(ctx, id)
	check("wait", err)
	if after.LastErrorCode != "" {
		log.Fatalf("refund failed: %s", after.LastErrorCode)
	}
	fmt.Println("still refundable:", after.RefundableAmount, "base units, status", after.Status)
}
