// Webhook endpoint: subscribes the given public URL, then serves it, verifying every
// delivery before it is read. The subscription is deleted on Ctrl-C.
//
//	MERCHANT_PRIVATE_KEY=0x… go run ./examples/06-webhooks https://your-host.example/rail0
//
// The gateway must be able to reach the URL: put a tunnel or a proxy in front of :8080.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"time"

	rail0 "github.com/commercelayer/rail0-go"
)

const (
	gateway = "https://api.rail0.xyz"
	domain  = "api.rail0.xyz"
)

func check(step string, err error) {
	if err != nil {
		log.Fatalf("%s: %v", step, err)
	}
}

// deliveries answers 401 to anything the gateway did not sign.
func deliveries(secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The RAW body: parsing and writing it again would change the signed bytes.
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || !rail0.VerifyWebhookRequest(secret, body, r.Header) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		var event struct {
			ID    string `json:"id"` // the same on a repeated delivery: skip the ones you have seen
			Topic string `json:"topic"`
		}
		if err := json.Unmarshal(body, &event); err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		fmt.Println(event.Topic, event.ID)
		w.WriteHeader(http.StatusNoContent)
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if len(os.Args) != 2 {
		log.Fatal("usage: 06-webhooks <public callback URL>")
	}
	key, err := rail0.HexToPrivateKey(os.Getenv("MERCHANT_PRIVATE_KEY"))
	check("MERCHANT_PRIVATE_KEY", err)
	merchant := rail0.NewClient(rail0.ClientOptions{BaseURL: gateway})
	_, err = merchant.Auth.Login(ctx, key, domain)
	check("login", err)

	// The secret is in this answer only: keep it with your other secrets.
	hook, err := merchant.Webhooks.Create(ctx, rail0.CreateWebhookRequest{
		Name:        "example",
		CallbackURL: os.Args[1],
		Topics:      []string{rail0.TopicPaymentsAuthorized, rail0.TopicPaymentsCaptured, rail0.TopicPaymentsRefunded},
	})
	check("create the webhook", err)

	server := &http.Server{Addr: ":8080", Handler: deliveries(hook.SharedSecret), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			log.Print(err)
			stop()
		}
	}()

	// A test event, signed like a real one: Delivered says whether the endpoint accepted it.
	result, err := merchant.Webhooks.Test(ctx, hook.ID)
	if err != nil {
		log.Print("test event: ", err)
	} else {
		fmt.Println("test event delivered:", result.Delivered, result.ErrorReason)
	}

	<-ctx.Done()
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(cleanup)
	check("delete the webhook", merchant.Webhooks.Delete(cleanup, hook.ID))
}
