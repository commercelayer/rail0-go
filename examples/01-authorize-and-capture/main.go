// Two-step payment: authorize (the funds move to escrow), then capture (escrow to merchant).
//
//	BUYER_PRIVATE_KEY=0x… MERCHANT_PRIVATE_KEY=0x… go run ./examples/01-authorize-and-capture
//
// It moves real funds on the chain below.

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

	chainID  = 5042 // Arc; Arc Testnet is 5042002
	usdc     = "0x3600000000000000000000000000000000000000"
	decimals = 6
	amount   = "50.00"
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

// settled waits for the outcome of a submit, which only queues the broadcast. Settled is not
// success, so the status is compared.
func settled(ctx context.Context, client *rail0.Client, id, want string) {
	payment, err := client.Payments.WaitUntilSettled(ctx, id)
	check("wait", err)
	if payment.Status != want {
		log.Fatalf("payment is %s, want %s", payment.Status, want)
	}
	fmt.Println(want)
}

func check(step string, err error) {
	if err != nil {
		log.Fatalf("%s: %v", step, err) // an *rail0.APIError carries Code and Hint()
	}
}

func main() {
	ctx := context.Background()

	// Each party has its own session: only the payer may create the payment, only the payee
	// may broadcast it.
	buyer, buyerKey, buyerAddress := session(ctx, "BUYER_PRIVATE_KEY")
	merchant, merchantKey, merchantAddress := session(ctx, "MERCHANT_PRIVATE_KEY")

	// The buyer creates the payment.
	created, err := buyer.Payments.Create(ctx, rail0.CreatePaymentRequest{
		ChainID: chainID,
		Mode:    "authorize",
		Amount:  amount,
		Token:   usdc,
		Payer:   buyerAddress,
		Payee:   merchantAddress,
	})
	check("create", err)
	id := created.Rail0Id
	fmt.Println("payment", id)

	// The buyer signs it. The payload is checked against the buyer's own terms first.
	units, err := rail0.ToBaseUnits(amount, decimals)
	check("amount", err)
	sig, err := rail0.SignSigningPayloadFor(created.SigningPayload, buyerKey, rail0.PayloadExpectation{
		ChainID: chainID, Token: usdc, To: created.Rail0Contract, Value: units,
	})
	check("sign", err)
	_, err = buyer.Payments.Sign(ctx, id, rail0.PayerSignatureRequest{Signature: rail0.PackSignature(sig)})
	check("deposit the signature", err)

	// The record every prepared transaction is checked against before the key signs it.
	payment, err := merchant.Payments.Get(ctx, id)
	check("get", err)

	// The merchant prepares, signs and submits the authorize.
	authorize, err := merchant.Payments.AuthorizePrepare(ctx, id)
	check("prepare the authorize", err)
	authorizeTx, err := rail0.SignTransactionFor(authorize.UnsignedTransaction, merchantKey,
		rail0.TxExpectation{Payment: payment, Operation: "authorize"})
	check("sign the authorize", err)
	_, err = merchant.Payments.Authorize(ctx, id, rail0.SubmitTransactionRequest{SignedTransaction: authorizeTx})
	check("submit the authorize", err)
	settled(ctx, merchant, id, "authorized")

	// The merchant prepares, signs and submits the capture.
	capture, err := merchant.Payments.CapturePrepare(ctx, id, amount)
	check("prepare the capture", err)
	captureTx, err := rail0.SignTransactionFor(capture.UnsignedTransaction, merchantKey,
		rail0.TxExpectation{Payment: payment, Operation: "capture", Amount: amount})
	check("sign the capture", err)
	_, err = merchant.Payments.Capture(ctx, id, rail0.SubmitTransactionRequest{SignedTransaction: captureTx})
	check("submit the capture", err)
	settled(ctx, merchant, id, "captured")
}
