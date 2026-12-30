// Dispute of a payment: the buyer opens it, then closes it. A dispute is a signal on the
// chain, it moves no funds.
//
//	BUYER_PRIVATE_KEY=0x… go run ./examples/05-dispute <payment id>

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
)

func check(step string, err error) {
	if err != nil {
		log.Fatalf("%s: %v", step, err) // an *rail0.APIError carries Code and Hint()
	}
}

func main() {
	ctx := context.Background()
	if len(os.Args) != 2 {
		log.Fatal("usage: 05-dispute <payment id>")
	}
	id := os.Args[1]
	key, err := rail0.HexToPrivateKey(os.Getenv("BUYER_PRIVATE_KEY"))
	check("BUYER_PRIVATE_KEY", err)
	buyer := rail0.NewClient(rail0.ClientOptions{BaseURL: gateway})
	_, err = buyer.Auth.Login(ctx, key, domain)
	check("login", err)
	payment, err := buyer.Payments.Get(ctx, id)
	check("get", err)

	// settled waits for the operation to land and stops when it failed.
	settled := func(step string) {
		after, err := buyer.Payments.WaitUntilSettled(ctx, id)
		check(step, err)
		if after.LastErrorCode != "" {
			log.Fatalf("%s failed: %s", step, after.LastErrorCode)
		}
		fmt.Println(step+": disputed =", after.Disputed)
	}

	// Open. The reason is optional: one of rail0.DisputeOpenReasons.
	open, err := buyer.Payments.DisputePrepare(ctx, id, rail0.DisputeOpenReasonNotReceived)
	check("prepare the dispute", err)
	signed, err := rail0.SignTransactionFor(open.UnsignedTransaction, key,
		rail0.TxExpectation{Payment: payment, Operation: "dispute"})
	check("sign the dispute", err)
	_, err = buyer.Payments.Dispute(ctx, id, rail0.SubmitTransactionRequest{SignedTransaction: signed})
	check("submit the dispute", err)
	settled("open")

	// Close. Its reasons are another list: rail0.DisputeCloseReasons.
	closing, err := buyer.Payments.CloseDisputePrepare(ctx, id, rail0.DisputeCloseReasonItemReceived)
	check("prepare the closing", err)
	signed, err = rail0.SignTransactionFor(closing.UnsignedTransaction, key,
		rail0.TxExpectation{Payment: payment, Operation: "close_dispute"})
	check("sign the closing", err)
	_, err = buyer.Payments.CloseDispute(ctx, id, rail0.SubmitTransactionRequest{SignedTransaction: signed})
	check("submit the closing", err)
	settled("close")

	history, err := buyer.Payments.Disputes(ctx, id)
	check("history", err)
	for _, d := range history.Data {
		fmt.Println(d.Status, "-", d.ReasonDescription, "-", d.CloseReasonDescription)
	}
}
