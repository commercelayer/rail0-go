package rail0

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Sign-up and claim are made as nobody: with an operator's token POST /signup is an
// invite, so the client's session must not travel with either.
func TestSignupAndClaimCarryNoSession(t *testing.T) {
	ctx := context.Background()
	bodies := map[string]map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/nonces" {
			_, _ = w.Write([]byte(`{"nonce":"abc123nonce9"}`))
			return
		}
		if v, sent := r.Header["Authorization"]; sent {
			t.Errorf("%s carried Authorization %q", r.URL.Path, v)
		}
		body := map[string]string{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies[r.Method+" "+r.URL.Path] = body
		if r.URL.Path == "/signup" {
			w.WriteHeader(202)
			_, _ = w.Write([]byte(`{"status":"check_your_email"}`))
			return
		}
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"token":"new-jwt","address":"0xf39f","account_id":"acc-1","name":"Shop"}`))
	}))
	defer srv.Close()
	c := NewClient(ClientOptions{BaseURL: srv.URL, Token: "operator", Headers: map[string]string{"authorization": "Bearer static"}})

	res, err := c.Auth.Signup(ctx, SignupRequest{Name: "Shop", Email: "a@b.example", Address: "0xf39f"})
	if err != nil || res.Status != "check_your_email" {
		t.Fatalf("Signup = %+v, %v", res, err)
	}
	if b := bodies["POST /signup"]; b["name"] != "Shop" || b["email"] != "a@b.example" || b["address"] != "0xf39f" {
		t.Errorf("signup body = %v", b)
	}
	if c.http.getToken() != "operator" {
		t.Error("Signup touched the session")
	}

	key, _ := HexToPrivateKey(payoutTestKey)
	session, err := c.Auth.ClaimWithKey(ctx, key, "app.rail0.xyz", "link-token", "2026-01")
	if err != nil || session.AccountID != "acc-1" {
		t.Fatalf("ClaimWithKey = %+v, %v", session, err)
	}
	b := bodies["POST /claim"]
	if b["token"] != "link-token" || b["terms_version"] != "2026-01" || len(b["signature"]) != 132 ||
		!strings.Contains(b["message"], "\n\nClaim this RAIL0 merchant account with this wallet\n\n") ||
		!strings.Contains(b["message"], "Nonce: abc123nonce9") {
		t.Errorf("claim body = %v", b)
	}
	if c.http.getToken() != "new-jwt" {
		t.Error("the client does not hold the claimed session")
	}
}
